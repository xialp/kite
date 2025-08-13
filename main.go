package main

import (
	"context"
	"embed"
	"flag"
	"io/fs"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	_ "net/http/pprof"

	"github.com/gin-gonic/gin"
	"github.com/zxh326/kite/pkg/auth"
	"github.com/zxh326/kite/pkg/common"
	"github.com/zxh326/kite/pkg/handlers"
	"github.com/zxh326/kite/pkg/handlers/resources"
	"github.com/zxh326/kite/pkg/kube"
	"github.com/zxh326/kite/pkg/middleware"
	"github.com/zxh326/kite/pkg/prometheus"
	"github.com/zxh326/kite/pkg/utils"
	"k8s.io/klog/v2"
)

//go:embed static
var static embed.FS

func setupStatic(r *gin.Engine) {
	assertsFS, err := fs.Sub(static, "static/assets")
	if err != nil {
		panic(err)
	}
	r.StaticFS("/assets", http.FS(assertsFS))
	r.NoRoute(func(c *gin.Context) {
		path := c.Request.URL.Path
		if len(path) >= 5 && path[:5] == "/api/" {
			c.JSON(http.StatusNotFound, gin.H{"error": "API endpoint not found"})
			return
		}

		content, err := static.ReadFile("static/index.html")
		if err != nil {
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Failed to read index.html"})
			return
		}

		htmlContent := string(content)
		if common.EnableAnalytics {
			// Inject analytics if enabled
			htmlContent = utils.InjectAnalytics(string(content))
		}

		// Set content type and serve modified HTML
		c.Header("Content-Type", "text/html; charset=utf-8")
		c.String(http.StatusOK, htmlContent)
	})
}


// 修改main函数，初始化默认集群客户端
func main() {
	klog.InitFlags(nil)
	flag.Parse()
	go func() {
		log.Println(http.ListenAndServe("localhost:6060", nil))
	}()

	// 加载环境变量和集群配置
	common.LoadEnvs()

	// 获取活动集群（从请求参数或默认）
	// 这里简化处理，实际应从请求上下文中获取
	activeCluster := "default" // 使用默认集群名称 "default" 而非空字符串

	// 创建Kubernetes客户端
	k8sClient, err := kube.NewK8sClient(activeCluster)
	if err != nil {
		klog.Fatalf("Failed to create Kubernetes client: %v", err)
	}

	// Try to initialize Prometheus client
	var promClient *prometheus.Client
	if common.PrometheusURL != "" {
		promClient, err = prometheus.NewClient(common.PrometheusURL)
		if err != nil {
			klog.Errorf("Failed to create Prometheus client: %v", err)
			promClient = nil
		}
	}

	// Setup router - 初始化路由器实例
	r := gin.Default()
	
	// 使用正确的参数调用函数
	setupAPIRouter(r, k8sClient, promClient)
	setupWebhookRouter(r, k8sClient)
	setupStatic(r)

	srv := &http.Server{
		Addr:    ":" + common.Port,
		Handler: r.Handler(),
	}
	go func() {
		if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			klog.Fatalf("Failed to start server: %v", err)
		}
	}()
	klog.Infof("Kite server started on port %s", common.Port)

	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit

	klog.Info("Shutting down server...")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		klog.Fatalf("Failed to shutdown server: %v", err)
	}
}

// 修改setupAPIRouter函数，使其能处理每个请求的集群参数
func setupAPIRouter(r *gin.Engine, defaultK8sClient *kube.K8sClient, promClient *prometheus.Client) {
	// 添加一个中间件，根据请求参数获取或切换集群
	r.Use(func(c *gin.Context) {
		clusterName := c.Query("cluster")
		if clusterName != "" {
			// 根据集群名称创建客户端
			k8sClient, err := kube.NewK8sClient(clusterName)
			if err != nil {
				c.JSON(http.StatusBadRequest, gin.H{"error": "Invalid cluster: " + err.Error()})
				c.Abort()
				return
			}
			// 将客户端存储在上下文中
			c.Set("k8sClient", k8sClient)
		} else {
			// 使用默认客户端
			c.Set("k8sClient", defaultK8sClient)
		}
		c.Next()
	})

	r.GET("/healthz", func(c *gin.Context) {
		c.JSON(http.StatusOK, gin.H{
			"status": "ok",
		})
	})

	// Auth routes (no auth required)
	authHandler := auth.NewAuthHandler()
	authGroup := r.Group("/api/auth")
	{
		authGroup.GET("/providers", authHandler.GetProviders)
		authGroup.POST("/login/password", authHandler.PasswordLogin)
		authGroup.GET("/login", authHandler.Login)
		authGroup.GET("/callback", authHandler.Callback)
		authGroup.POST("/logout", authHandler.Logout)
		authGroup.POST("/refresh", authHandler.RefreshToken)
		authGroup.GET("/user", authHandler.RequireAuth(), authHandler.GetUser)
	}

	// API routes group (protected)
	api := r.Group("/api/v1")
	api.Use(authHandler.RequireAuth(), middleware.ReadonlyMiddleware())
	{
// 原代码中声明的 overviewHandler 未被使用，已删除该声明
api.GET("/overview", func(c *gin.Context) {
	k8sClient, _ := c.MustGet("k8sClient").(*kube.K8sClient)
	handler := handlers.NewOverviewHandler(k8sClient, promClient)
	handler.GetOverview(c)
})

// 保留一个资源使用历史路由
api.GET("/prometheus/resource-usage-history", func(c *gin.Context) {
	k8sClient, _ := c.MustGet("k8sClient").(*kube.K8sClient)
	promClient, _ := c.MustGet("promClient").(*prometheus.Client)
	promHandler := handlers.NewPromHandler(promClient, k8sClient)
	promHandler.GetResourceUsageHistory(c)
})

// 修复 Pod 指标路由
api.GET("/prometheus/pods/:namespace/:podName/metrics", func(c *gin.Context) {
	k8sClient, _ := c.MustGet("k8sClient").(*kube.K8sClient)
	promClient, _ := c.MustGet("promClient").(*prometheus.Client)
	promHandler := handlers.NewPromHandler(promClient, k8sClient)
	promHandler.GetPodMetrics(c)
})

// 统一其他路由处理方式
api.GET("/logs/:namespace/:podName", func(c *gin.Context) {
	k8sClient, _ := c.MustGet("k8sClient").(*kube.K8sClient)
	logsHandler := handlers.NewLogsHandler(k8sClient)
	logsHandler.GetPodLogs(c)
})

api.GET("/terminal/:namespace/:podName/ws", func(c *gin.Context) {
	k8sClient, _ := c.MustGet("k8sClient").(*kube.K8sClient)
	terminalHandler := handlers.NewTerminalHandler(k8sClient)
	terminalHandler.HandleTerminalWebSocket(c)
})

api.GET("/node-terminal/:nodeName/ws", func(c *gin.Context) {
	k8sClient, _ := c.MustGet("k8sClient").(*kube.K8sClient)
	nodeTerminalHandler := handlers.NewNodeTerminalHandler(k8sClient)
	nodeTerminalHandler.HandleNodeTerminalWebSocket(c)
})

api.GET("/search", func(c *gin.Context) {
	k8sClient, _ := c.MustGet("k8sClient").(*kube.K8sClient)
	searchHandler := handlers.NewSearchHandler(k8sClient)
	searchHandler.GlobalSearch(c)
})

api.POST("/resources/apply", func(c *gin.Context) {
	k8sClient, _ := c.MustGet("k8sClient").(*kube.K8sClient)
	resourceApplyHandler := handlers.NewResourceApplyHandler(k8sClient)
	resourceApplyHandler.ApplyResource(c)
})

resources.RegisterRoutes(api, k8sClient)
	}
}

func setupWebhookRouter(r *gin.Engine, k8sClient *kube.K8sClient) {
	webhookGroup := r.Group("/api/v1/webhooks", gin.BasicAuth(gin.Accounts{
		common.WebhookUsername: common.WebhookPassword,
	}))
	{
		webhookHandler := handlers.NewWebhookHandler(k8sClient)
		webhookGroup.POST("/events", webhookHandler.HandleWebhook)
	}
}