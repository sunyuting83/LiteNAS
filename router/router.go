package router

import (
	"LiteNAS/controller/File"
	"LiteNAS/controller/Market"
	"LiteNAS/controller/Network"
	"LiteNAS/controller/Shares"
	"LiteNAS/controller/Storage"
	"LiteNAS/controller/System"
	"LiteNAS/controller/Users"
	"LiteNAS/middleware"
	"net/http"

	"github.com/gin-gonic/gin"
)

// InitRouter make router
func InitRouter(secretKey string, currentPath string, formMemory int64) *gin.Engine {
	r := gin.Default()

	// 设置上传限制
	r.MaxMultipartMemory = formMemory << 20 // MB 转字节

	middleware.InitWS() // 初始化 WS 管理器

	// 开放登录接口
	public := r.Group("/api")
	{
		public.POST("/login", Users.Sgin(secretKey)) // 登录接口放在这里

	}
	private := r.Group("/api")
	private.Use(middleware.AuthMiddleware(secretKey))
	{
		// 文件管理相关的路由，额外挂载 FilePolicy 中间件
		fileApi := private.Group("/file")
		fileApi.Use(middleware.FilePolicy())
		{
			// 对应 controller/File/List.go 中的 GetList 函数
			fileApi.GET("/list", File.GetList)
			fileApi.GET("/download", File.Download)
			fileApi.POST("/upload", File.Upload)
			fileApi.POST("/delete", File.Delete)
		}

		systemApi := private.Group("/system") // private 组已经使用了 AuthMiddleware
		{
			systemApi.GET("/monitor", func(c *gin.Context) {
				// 执行到这里，说明 AuthMiddleware 已经验证 Token 通过了
				// 我们只需要在这里完成协议升级
				conn, err := middleware.WSUpgrader.Upgrade(c.Writer, c.Request)
				if err != nil {
					return
				}
				go conn.ReadLoop()
			})

			systemAdminApi := systemApi.Group("")
			systemAdminApi.Use(middleware.AdminOnlyMiddleware())
			{
				systemAdminApi.GET("/info", System.GetInfo)
				systemAdminApi.POST("/power", System.PowerControl)
				systemAdminApi.POST("/hostname", System.UpdateHostname)
				systemAdminApi.POST("/time", System.UpdateTime)
				systemAdminApi.GET("/timezones", System.ListTimezones)
			}
		}

		storageApi := private.Group("/storage")
		{
			storageApi.GET("/list", Storage.GetDiskLayout)      // 查看磁盘状态
			storageApi.POST("/mount", Storage.MountPartition)   // 挂载
			storageApi.POST("/umount", Storage.UmountPartition) // 卸载
			storageApi.POST("/format", Storage.FormatDisk)      // 格式化
			storageApi.POST("/init", Storage.InitRawDisk)       // 初始化新盘
			storageApi.POST("/lvm/create", Storage.CreateLVM)
			storageApi.GET("/lvm/status", Storage.GetLVMStatus)
			storageApi.POST("/lvm/extend", Storage.ExtendLVM)
			storageApi.POST("/lvm/remove", Storage.RemoveLV)
			storageApi.GET("/lvm/health", Storage.CheckLVMHealth)
			storageApi.GET("/lvm/smart", Storage.GetDiskSmartInfo)
		}

		networkApi := private.Group("/network")
		networkApi.Use(middleware.AdminOnlyMiddleware())
		{
			networkApi.GET("/interfaces", Network.ListInterfaces)
			networkApi.POST("/ipv4", Network.ConfigureIPv4)
			networkApi.POST("/ipv6", Network.ToggleIPv6)
			networkApi.POST("/confirm", Network.ConfirmNetwork)
		}

		sharesApi := private.Group("/shares")
		{
			sharesApi.GET("", Shares.ListShares)
			sharesApi.GET("/paths", Shares.ListSharePaths)
			sharesApi.POST("", Shares.CreateShare)
			sharesApi.PUT("/:id", Shares.UpdateShare)
			sharesApi.DELETE("/:id", Shares.DeleteShare)
			sharesApi.POST("/:id/join", Shares.JoinShare)
		}

		marketApi := private.Group("/market")
		marketApi.Use(middleware.AdminOnlyMiddleware())
		{
			marketApi.GET("/registry", Market.GetRegistry)
			marketApi.GET("/settings", Market.GetSettings)
			marketApi.PUT("/settings", Market.UpdateSettings)
			marketApi.POST("/install", Market.InstallPlugin)
			marketApi.POST("/upload", Market.UploadPlugin)
		}

		pluginsApi := private.Group("/plugins")
		{
			pluginsApi.GET("/installed", Market.ListInstalled)
			pluginsApi.DELETE("/:id", middleware.AdminOnlyMiddleware(), Market.UninstallPlugin)
			adminOnly := middleware.AdminOnlyMiddleware()
			pluginsApi.Any("/:id/*path", func(c *gin.Context) {
				if c.Request.Method == http.MethodPost && c.Param("path") == "/action" {
					adminOnly(c)
					if c.IsAborted() {
						return
					}
					Market.PluginAction(c)
					return
				}
				Market.ProxyPluginHTTP(c)
			})
		}

	}

	// Serve plugin static frontend assets from /var/lib/litenas/plugins/<id>/web/
	r.GET("/plugins/:id/web/*filepath", Market.ServePluginWeb)

	return r
}
