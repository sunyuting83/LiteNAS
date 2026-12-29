package main

import (
	Badger "LiteNAS/badger"
	"LiteNAS/controller/Network"
	"LiteNAS/database"
	"LiteNAS/middleware"
	"LiteNAS/router"
	"LiteNAS/service/plugin"
	"LiteNAS/service/sharedriver"
	"LiteNAS/utils"
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/gin-gonic/gin"
)

func main() {
	// 1. 获取程序运行目录
	currentPath, err := os.Getwd() // 或者继续用你的 utils.GetCurrentPath
	if err != nil {
		log.Fatalf("获取目录失败: %v", err)
	}

	// 2. 加载/初始化配置
	conf, err := utils.CheckConfig(currentPath)
	if err != nil {
		log.Printf("配置文件错误: %v\n程序将在10秒后退出", err)
		time.Sleep(10 * time.Second)
		return
	}

	// 3. 初始化数据库
	// 密码哈希: 建议在 logic 层做，这里为了兼容你之前的逻辑
	adminHash := utils.MD5(fmt.Sprintf("%s%s", conf.AdminPWD, conf.SECRET_KEY))
	database.InitDB(adminHash)

	// 4. 延迟关闭数据库资源 (修复 Close 问题)
	defer database.CloseDB()
	defer Badger.BadgerDB.Close()

	// 5. 初始化网络驱动与局域网发现服务
	Network.InitDefaultController()
	if err := sharedriver.SyncNFSSubnet(); err != nil {
		log.Printf("同步 NFS 网段配置失败: %v", err)
	}
	httpPort, err := strconv.Atoi(conf.Port)
	if err != nil || httpPort <= 0 {
		httpPort = 13008
	}
	discoverySvc, err := Network.StartDiscovery(httpPort)
	if err != nil {
		log.Printf("启动局域网发现服务失败: %v", err)
	} else {
		defer discoverySvc.Shutdown()
	}

	// 6. 初始化路由
	gin.SetMode(gin.DebugMode)
	app := router.InitRouter(conf.SECRET_KEY, currentPath, conf.FormMemory)

	// 6.5 初始化插件框架 gRPC 服务并异步自启动已启用插件
	pluginMgr := plugin.DefaultManager()
	pluginMgr.SetDB(database.DB)
	coreGRPC, err := plugin.StartCoreGRPCServer(plugin.CoreServerConfig{
		SocketPath:     pluginMgr.CoreSocketPath(),
		DB:             database.DB,
		SecretVerifier: pluginMgr.VerifySecret,
		TokenVerifier: func(token string) (bool, uint64, string, string) {
			decrypted, err := utils.DecryptByAes(token, []byte(conf.SECRET_KEY))
			if err != nil {
				return false, 0, "", ""
			}
			val, err := Badger.Get([]byte("token:info:" + string(decrypted)))
			if err != nil || val == "" {
				return false, 0, "", ""
			}
			var cacheData struct {
				UserID uint   `json:"user_id"`
				Token  string `json:"token"`
			}
			if err := json.Unmarshal([]byte(val), &cacheData); err != nil || cacheData.UserID == 0 {
				return false, 0, "", ""
			}
			user, err := database.CheckUserID(cacheData.UserID)
			if err != nil || user.Status != 0 {
				return false, 0, "", ""
			}
			role := "user"
			if user.IsAdmin {
				role = "admin"
			}
			return true, uint64(user.ID), user.UserName, role
		},
		EventEmitter: func(eventType, payloadJSON string) {
			msg := middleware.Message{
				Type: eventType,
				Data: payloadJSON,
			}
			if data, err := json.Marshal(msg); err == nil {
				middleware.Manager.Broadcast(data)
			}
		},
		HostnameProvider: func() string {
			if v, ok, err := database.GetSystemSetting("hostname"); err == nil && ok && v != "" {
				return v
			}
			host, _ := os.Hostname()
			return host
		},
	})
	if err != nil {
		log.Printf("启动插件 gRPC 服务失败: %v", err)
	} else {
		defer coreGRPC.Stop()
	}
	defer pluginMgr.StopAll()
	pluginMgr.AutoStartAll(database.DB)

	srv := &http.Server{
		Addr:    ":" + conf.Port,
		Handler: app,
	}

	// 6. 优雅启动
	go func() {
		log.Printf("LiteNAS Core 运行在端口 %s\n", conf.Port)
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			log.Fatalf("服务启动失败: %v", err)
		}
	}()

	// 7. 信号监听 (支持 Interrupt 和 Terminate)
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, os.Interrupt, syscall.SIGTERM)
	<-quit

	log.Println("正在关闭服务...")

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	if err := srv.Shutdown(ctx); err != nil {
		log.Fatal("服务器强制关闭:", err)
	}

	log.Println("LiteNAS 已安全退出")
}
