package File

import (
	"LiteNAS/utils"
	"net/http"
	"os"
	"path/filepath"
	"strings"

	"github.com/gin-gonic/gin"
)

// FileItem 统一的输出结构
type FileItem struct {
	Name    string `json:"name"`
	Path    string `json:"path"`
	IsDir   bool   `json:"is_dir"`
	Size    string `json:"size"`
	Ext     string `json:"ext"`
	ModTime string `json:"mod_time"`
}

// 全局定义需要屏蔽的系统文件/文件夹名单（不区分大小写）
var blacklistedNames = []string{
	"lost+found",                // Linux 分区修复残留
	"$recycle.bin",              // Windows 回收站
	"system volume information", // Windows 系统卷信息
	".ds_store",                 // macOS 文件夹属性缓存
	".thumbs.db",                // Windows 缩略图缓存
}

// shouldIgnoreFile 检查文件名是否应当被过滤
// 增加了 showHidden 参数，如果为 true，则跳过以 '.' 开头的隐藏文件检查
func shouldIgnoreFile(name string, showHidden bool) bool {
	// 1. 如果前端没有要求显示隐藏文件，才去过滤以 . 开头的文件
	if !showHidden {
		if len(name) > 0 && name[0] == '.' {
			return true
		}
	} else {
		// 如果开启了显示隐藏文件，我们依然要放行特殊的 '.' 和 '..' 以外的普通隐藏盘，
		// 但像 macOS 的 .DS_Store 这种纯垃圾缓存，即使用户开了“显示隐藏”，往往也不想看到它。
		// 所以这里只对 .DS_Store 等黑名单做二次拦截
		if name == ".DS_Store" || strings.ToLower(name) == ".ds_store" {
			return true
		}
	}

	// 2. 转为小写，匹配系统级黑名单（实现不区分大小写匹配）
	lowerName := strings.ToLower(name)
	for _, blacklistItem := range blacklistedNames {
		if lowerName == blacklistItem {
			return true
		}
	}

	return false
}

// GetList 读取目录接口
func GetList(c *gin.Context) {
	// 1. 获取中间件校验后的物理路径 (例如: /mnt/sda1/videos)
	realPath := c.GetString("validated_path")

	// 2. 获取前端传来的参数：是否显示隐藏文件
	// 前端请求示例：/api/v1/file/list?show_hidden=true
	showHiddenParam := c.Query("show_hidden")
	showHidden := showHiddenParam == "true"

	// 系统根目录常量，用于计算相对路径
	const dataRoot = "/mnt"

	// 3. 读取目录内容
	entries, err := os.ReadDir(realPath)
	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{"status": 1, "msg": "读取目录失败"})
		return
	}

	var dirs []FileItem
	var files []FileItem

	for _, entry := range entries {
		name := entry.Name()

		// 4. 调用黑名单过滤器，传入动态开关状态
		if shouldIgnoreFile(name, showHidden) {
			continue
		}

		info, err := entry.Info()
		if err != nil {
			continue
		}

		// 计算相对路径（去掉 /mnt 前缀），方便前端展示和下次请求
		relPath, _ := filepath.Rel(dataRoot, filepath.Join(realPath, name))

		item := FileItem{
			Name:    name,
			Path:    relPath,
			IsDir:   entry.IsDir(),
			ModTime: info.ModTime().Format("2006-01-02 15:04:05"),
		}

		if entry.IsDir() {
			item.Ext = "dir"
			item.Size = "-"
			dirs = append(dirs, item)
		} else {
			item.Ext = filepath.Ext(name)
			item.Size = utils.FormatFileSize(info.Size())
			files = append(files, item)
		}
	}

	// 合并：文件夹排在前面
	c.JSON(http.StatusOK, gin.H{
		"status": 0,
		"data":   append(dirs, files...),
	})
}
