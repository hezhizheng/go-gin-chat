package go_ws

import (
	"encoding/json"
	"go-gin-chat/models"
	"go-gin-chat/services/helper"
	"go-gin-chat/services/safe"
	"go-gin-chat/ws"
	"log"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/jianfengye/collection"
)

// 客户端连接详情
type wsClients struct {
	Conn *websocket.Conn `json:"conn"`

	RemoteAddr string `json:"remote_addr"`

	Uid string `json:"uid"`

	Username string `json:"username"`

	RoomId string `json:"room_id"`

	AvatarId string `json:"avatar_id"`
}

type msgData struct {
	Uid      string        `json:"uid"`
	Username string        `json:"username"`
	AvatarId string        `json:"avatar_id"`
	ToUid    string        `json:"to_uid"`
	Content  string        `json:"content"`
	ImageUrl string        `json:"image_url"`
	RoomId   string        `json:"room_id"`
	Count    int           `json:"count"`
	List     []interface{} `json:"list"`
	Time     int64         `json:"time"`
}

// client & serve 的消息体
type msg struct {
	Status int             `json:"status"`
	Data   msgData         `json:"data"`
	Conn   *websocket.Conn `json:"conn"`
}

type pingStorage struct {
	Conn       *websocket.Conn `json:"conn"`
	RemoteAddr string          `json:"remote_addr"`
	Time       int64           `json:"time"`
}

// 变量定义初始化
var (
	wsUpgrader = websocket.Upgrader{}

	clientMsg = msg{}

	mutex = sync.Mutex{}

	//rooms = [roomCount + 1][]wsClients{}
	rooms = make(map[int][]interface{})

	enterRooms = make(chan wsClients)

	sMsg = make(chan msg)

	offline = make(chan *websocket.Conn, 1024)

	chNotify = make(chan int, 1)

	pingMap []interface{}

	roomsMu = sync.RWMutex{}

	pingMu = sync.Mutex{}

	clientMsgLock = sync.Mutex{}
)

// 定义消息类型
const msgTypeOnline = 1        // 上线
const msgTypeOffline = 2       // 离线
const msgTypeSend = 3          // 消息发送
const msgTypeGetOnlineUser = 4 // 获取用户列表
const msgTypePrivateChat = 5   // 私聊

const roomCount = 6 // 房间总数

const pongWait = 70 * time.Second

const writeWait = 10 * time.Second

type GoServe struct {
	ws.ServeInterface
}

func (goServe *GoServe) RunWs(gin *gin.Context) {
	// 使用 channel goroutine
	Run(gin)
}

func (goServe *GoServe) GetOnlineUserCount() int {
	return GetOnlineUserCount()
}

func (goServe *GoServe) GetOnlineRoomUserCount(roomId int) int {
	return GetOnlineRoomUserCount(roomId)
}

func Run(gin *gin.Context) {

	// @see https://github.com/gorilla/websocket/issues/523
	wsUpgrader.CheckOrigin = func(r *http.Request) bool { return true }

	c, err := wsUpgrader.Upgrade(gin.Writer, gin.Request, nil)
	if err != nil {
		log.Println("WebSocket upgrade error:", err)
		return
	}

	defer c.Close()
	done := make(chan struct{})
	doneOnce := sync.Once{}

	c.SetReadDeadline(time.Now().Add(pongWait))
	c.SetPongHandler(func(string) error {
		c.SetReadDeadline(time.Now().Add(pongWait))
		return nil
	})

	go read(c, done, &doneOnce)
	go write(done)

	// 等待 done 信号，确保连接断开后 goroutine 能正确退出
	<-done

}

// HandelOfflineCoon 定时任务清理没有心跳的连接
func HandelOfflineCoon() {

	pingMu.Lock()
	objColl := collection.NewObjCollection(pingMap)
	staleConns := make([]*websocket.Conn, 0)
	retColl := safe.Safety.Do(func() interface{} {
		return objColl.Reject(func(obj interface{}, index int) bool {
			nowTime := time.Now().Unix()
			timeDiff := nowTime - obj.(pingStorage).Time
			// log.Println("timeDiff", nowTime, obj.(pingStorage).Time, timeDiff)
			if timeDiff > 60 { // 超过 60s 没有心跳 主动断开连接
				staleConns = append(staleConns, obj.(pingStorage).Conn)
				return true
			}
			return false
		})
	}).(collection.ICollection)

	interfaces, _ := retColl.ToInterfaces()

	pingMap = interfaces
	pingMu.Unlock()

	for _, conn := range staleConns {
		queueOffline(conn)
	}
}

func appendPing(c *websocket.Conn) {
	pingMu.Lock()
	defer pingMu.Unlock()

	objColl := collection.NewObjCollection(pingMap)

	// 先删除相同的
	retColl := safe.Safety.Do(func() interface{} {
		return objColl.Reject(func(obj interface{}, index int) bool {
			if obj.(pingStorage).RemoteAddr == c.RemoteAddr().String() {
				return true
			}
			return false
		})
	}).(collection.ICollection)

	// 再追加
	retColl = safe.Safety.Do(func() interface{} {
		return retColl.Append(pingStorage{
			Conn:       c,
			RemoteAddr: c.RemoteAddr().String(),
			Time:       time.Now().Unix(),
		})
	}).(collection.ICollection)

	interfaces, _ := retColl.ToInterfaces()

	pingMap = interfaces

}

func read(c *websocket.Conn, done chan<- struct{}, doneOnce *sync.Once) {

	defer func() {
		//捕获read抛出的panic
		if err := recover(); err != nil {
			log.Println("read发生错误", err)
			//panic(nil)
		}
	}()

	for {
		_, message, err := c.ReadMessage()
		//log.Println("client message", string(message), c.RemoteAddr())
		if err != nil { // 离线通知
			queueOffline(c)
			log.Println("ReadMessage error1", err)
			c.Close()
			doneOnce.Do(func() {
				close(done)
			})
			return
		}

		// 处理心跳响应 , heartbeat为与客户端约定的值
		if string(message) == `heartbeat` {
			c.SetReadDeadline(time.Now().Add(pongWait))
			appendPing(c)
			// log.Println("heartbeat pingMap：", pingMap)
			_ = safeWrite(c, websocket.TextMessage, []byte(`{"status":0,"data":"heartbeat ok"}`))
			continue
		}

		var parsedMsg msg
		if err := json.Unmarshal(message, &parsedMsg); err != nil {
			log.Println("json unmarshal error", err)
			continue
		}

		clientMsgLock.Lock()
		clientMsg = parsedMsg
		// 保存需要使用的字段到局部变量
		dataUid := clientMsg.Data.Uid
		status := clientMsg.Status
		dataUsername := clientMsg.Data.Username
		dataAvatarId := clientMsg.Data.AvatarId
		dataRoomId := clientMsg.Data.RoomId
		clientMsgLock.Unlock()

		//fmt.Println("来自客户端的消息", clientMsg, c.RemoteAddr())
		if dataUid != "" {
			if status == msgTypeOnline { // 进入房间，建立连接
				enterRooms <- wsClients{
					Conn:       c,
					RemoteAddr: c.RemoteAddr().String(),
					Uid:        dataUid,
					Username:   dataUsername,
					RoomId:     dataRoomId,
					AvatarId:   dataAvatarId,
				}
			}

			_, serveMsg := formatServeMsgStr(status, c, parsedMsg)
			sMsg <- serveMsg
		}
	}
}

func queueOffline(c *websocket.Conn) {
	select {
	case offline <- c:
	default:
		disconnect(c)
	}
}

func safeWrite(conn *websocket.Conn, messageType int, data []byte) error {
	chNotify <- 1
	defer func() {
		<-chNotify
	}()
	conn.SetWriteDeadline(time.Now().Add(writeWait))
	return conn.WriteMessage(messageType, data)
}

func write(done <-chan struct{}) {

	defer func() {
		//捕获write抛出的panic
		if err := recover(); err != nil {
			log.Println("write发生错误", err)
			//panic(err)
		}
	}()

	for {
		select {
		case <-done: // 当 done 通道关闭时，退出 write 函数
			return
		case r := <-enterRooms:
			handleConnClients(r)
		case cl := <-sMsg:
			serveMsgStr, _ := json.Marshal(cl)
			switch cl.Status {
			case msgTypeOnline, msgTypeSend:
				notify(cl.Conn, string(serveMsgStr), cl.Data.RoomId)
			case msgTypeGetOnlineUser:
				_ = safeWrite(cl.Conn, websocket.TextMessage, serveMsgStr)
			case msgTypePrivateChat:
				toC := findToUserCoonClient(cl.Data.ToUid, cl.Data.RoomId)
				if toC != nil {
					_ = safeWrite(toC.(wsClients).Conn, websocket.TextMessage, serveMsgStr)
				}
			}
		case o := <-offline:
			disconnect(o)
		}
	}
}

func handleConnClients(client wsClients) {
	roomIdInt, _ := strconv.Atoi(client.RoomId)

	roomsMu.Lock()
	objColl := collection.NewObjCollection(rooms[roomIdInt])
	duplicateConns := make([]*websocket.Conn, 0)

	retColl := safe.Safety.Do(func() interface{} {
		return objColl.Reject(func(item interface{}, key int) bool {
			if item.(wsClients).Uid == client.Uid {
				duplicateConns = append(duplicateConns, item.(wsClients).Conn)
				return true
			}
			return false
		})
	}).(collection.ICollection)

	retColl = safe.Safety.Do(func() interface{} {
		return retColl.Append(client)
	}).(collection.ICollection)

	interfaces, _ := retColl.ToInterfaces()

	rooms[roomIdInt] = interfaces
	roomsMu.Unlock()

	for _, conn := range duplicateConns {
		_ = safeWrite(conn, websocket.TextMessage, []byte(`{"status":-1,"data":[]}`))
	}
}

// 获取私聊的用户连接
func findToUserCoonClient(toUserUid string, roomId string) interface{} {
	roomIdInt, _ := strconv.Atoi(roomId)

	roomsMu.RLock()
	defer roomsMu.RUnlock()

	assignRoom := rooms[roomIdInt]
	for _, c := range assignRoom {
		stringUid := c.(wsClients).Uid
		if stringUid == toUserUid {
			return c
		}
	}

	return nil
}

// 统一消息发放
func notify(conn *websocket.Conn, msg string, roomId string) {
	roomIdInt, _ := strconv.Atoi(roomId)

	roomsMu.RLock()
	assignRoom := rooms[roomIdInt]
	clients := append([]interface{}(nil), assignRoom...)
	roomsMu.RUnlock()

	for _, con := range clients {
		if con.(wsClients).RemoteAddr != conn.RemoteAddr().String() {
			_ = safeWrite(con.(wsClients).Conn, websocket.TextMessage, []byte(msg))
		}
	}
}

// 离线通知
func disconnect(conn *websocket.Conn) {
	if conn == nil {
		return
	}

	remoteAddr := conn.RemoteAddr().String()
	disMsg := ""
	roomClients := make([]interface{}, 0)
	var matchedConn *websocket.Conn

	// 从 rooms 中移除客户端
	// 遍历所有房间按 RemoteAddr 找到该连接，避免依赖全局 clientMsg 的房间号（多用户时会被其他消息覆盖）
	roomsMu.Lock()
	for roomIdInt := 1; roomIdInt <= roomCount; roomIdInt++ {
		objColl := collection.NewObjCollection(rooms[roomIdInt])

		found := false

		retColl := safe.Safety.Do(func() interface{} {
			return objColl.Reject(func(item interface{}, key int) bool {
				if item.(wsClients).RemoteAddr == remoteAddr {

					found = true
					matchedConn = item.(wsClients).Conn

					data := msgData{
						Username: item.(wsClients).Username,
						Uid:      item.(wsClients).Uid,
						Time:     time.Now().UnixNano() / 1e6, // 13位  10位 => now.Unix()
					}

					jsonStrServeMsg := msg{
						Status: msgTypeOffline,
						Data:   data,
					}
					serveMsgStr, _ := json.Marshal(jsonStrServeMsg)

					disMsg = string(serveMsgStr)

					return true
				}
				return false
			})
		}).(collection.ICollection)

		if !found {
			continue
		}

		interfaces, _ := retColl.ToInterfaces()
		rooms[roomIdInt] = interfaces
		roomClients = append([]interface{}(nil), interfaces...)
		break
	}
	roomsMu.Unlock()

	if matchedConn != nil {
		matchedConn.Close()
	} else {
		conn.Close()
	}

	// 通知该房间其他客户端 该用户离线
	if disMsg != "" {
		for _, con := range roomClients {
			if con.(wsClients).RemoteAddr != remoteAddr {
				_ = safeWrite(con.(wsClients).Conn, websocket.TextMessage, []byte(disMsg))
			}
		}
	}

	// 从 pingMap 中移除客户端，避免内存泄漏
	pingMu.Lock()
	objCollPing := collection.NewObjCollection(pingMap)
	retCollPing := safe.Safety.Do(func() interface{} {
		return objCollPing.Reject(func(obj interface{}, index int) bool {
			if obj.(pingStorage).RemoteAddr == remoteAddr {
				return true
			}
			return false
		})
	}).(collection.ICollection)

	pingInterfaces, _ := retCollPing.ToInterfaces()
	pingMap = pingInterfaces
	pingMu.Unlock()
}

// 格式化传送给客户端的消息数据
func formatServeMsgStr(status int, conn *websocket.Conn, clientMsg msg) ([]byte, msg) {
	// 将需要使用的字段复制到局部变量
	username := clientMsg.Data.Username
	uid := clientMsg.Data.Uid
	roomId := clientMsg.Data.RoomId
	avatarId := clientMsg.Data.AvatarId
	content := clientMsg.Data.Content
	toUidStr := clientMsg.Data.ToUid
	imageUrl := clientMsg.Data.ImageUrl

	roomIdInt, _ := strconv.Atoi(roomId)

	//log.Println(reflect.TypeOf(var))

	data := msgData{
		Username: username,
		Uid:      uid,
		RoomId:   roomId,
		Time:     time.Now().UnixNano() / 1e6, // 13位  10位 => now.Unix()
	}

	if status == msgTypeSend || status == msgTypePrivateChat {
		data.AvatarId = avatarId

		data.Content = content
		if helper.MbStrLen(content) > 800 {
			// 直接截断
			data.Content = string([]rune(content)[:800])
		}

		toUid, _ := strconv.Atoi(toUidStr)

		// 保存消息
		intUid, _ := strconv.Atoi(uid)

		if imageUrl != "" {
			// 存在图片
			models.SaveContent(map[string]interface{}{
				"user_id":    intUid,
				"to_user_id": toUid,
				"content":    data.Content,
				"room_id":    data.RoomId,
				"image_url":  imageUrl,
			})
		} else {
			models.SaveContent(map[string]interface{}{
				"user_id":    intUid,
				"to_user_id": toUid,
				"content":    data.Content,
				"room_id":    data.RoomId,
			})
		}

	}

	if status == msgTypeGetOnlineUser {
		roomsMu.RLock()
		ro := rooms[roomIdInt]
		data.Count = len(ro)
		data.List = append([]interface{}(nil), ro...)
		roomsMu.RUnlock()
	}

	jsonStrServeMsg := msg{
		Status: status,
		Data:   data,
		Conn:   conn,
	}
	serveMsgStr, _ := json.Marshal(jsonStrServeMsg)

	return serveMsgStr, jsonStrServeMsg
}

func getRoomId() (string, int) {
	// 读取clientMsg需要加锁
	clientMsgLock.Lock()
	roomId := clientMsg.Data.RoomId
	clientMsgLock.Unlock()

	roomIdInt, _ := strconv.Atoi(roomId)
	return roomId, roomIdInt
}

// =======================对外方法=====================================

func GetOnlineUserCount() int {
	num := 0
	for i := 1; i <= roomCount; i++ {
		num = num + GetOnlineRoomUserCount(i)
	}
	return num
}

func GetOnlineRoomUserCount(roomId int) int {
	roomsMu.RLock()
	defer roomsMu.RUnlock()

	return len(rooms[roomId])
}
