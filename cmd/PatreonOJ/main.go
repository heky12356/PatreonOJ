package main

import (
	"context"
	"errors"
	"html/template"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"patreonoj/internal/config"
	"patreonoj/internal/graph"
	"patreonoj/internal/models"
	"patreonoj/internal/oss"
	"patreonoj/internal/routers"
	"patreonoj/internal/services/assessment"

	"github.com/gin-gonic/gin"
)

// UnixToTime 将Unix时间戳转换为格式化的时间字符串
func UnixToTime(timestamp int64) string {
	return time.Unix(timestamp, 0).Format("2006-01-02 15:04:05")
}

func main() {
	// 初始化配置
	configPath := "config.yaml"
	if err := config.InitConfig(configPath); err != nil {
		log.Fatalf("配置初始化失败: %v", err)
	}

	// 初始化数据库
	if err := models.InitDB(); err != nil {
		log.Fatalf("数据库初始化失败: %v", err)
	}

	// 自动迁移数据库表
	if err := models.AutoMigrate(); err != nil {
		log.Fatalf("数据库表迁移失败: %v", err)
	}
	if err := models.InstallPracticeMap(models.DB); err != nil {
		log.Fatalf("知识地图初始化失败: %v", err)
	}
	if err := models.InstallPrerequisiteSeeds(models.DB); err != nil {
		log.Fatalf("知识先修依赖网络初始化失败: %v", err)
	}
	if err := models.InstallExtendedCatalogV2(models.DB); err != nil {
		log.Fatalf("竞赛高频知识目录增量升级失败: %v", err)
	}
	if err := assessment.MigrateKnowledge(models.DB); err != nil {
		log.Fatalf("知识与证据迁移失败: %v", err)
	}
	if err := models.EnsureInitialCoordinates(models.DB); err != nil {
		log.Fatalf("题目四维知识坐标初始化失败: %v", err)
	}
	if sqlDB, err := models.DB.DB(); err == nil {
		defer sqlDB.Close()
	}

	// 初始化OJ首页数据
	if err := models.InitOjOverView(); err != nil {
		log.Fatalf("OJ首页数据初始化失败: %v", err)
	}

	// 初始化OSS客户端
	ossClient, err := oss.NewOSSClient(
		config.GlobalConfig.OSS.Address,
		config.GlobalConfig.OSS.PublicAddress,
		config.GlobalConfig.OSS.AccessKey,
		config.GlobalConfig.OSS.SecretKey,
	)
	if err != nil {
		log.Fatalf("OSS初始化失败: %v", err)
	} else {
		log.Printf("OSS初始化成功: %s", config.GlobalConfig.OSS.Address)
		// 自动创建存储桶
		ctx, cancelOSS := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancelOSS()
		bucketName := config.GlobalConfig.OSS.BucketName
		if bucketName == "" {
			bucketName = "patreon-oj-cases" // 默认值
		}
		if err := ossClient.CreateBucket(ctx, bucketName); err != nil {
			log.Printf("Warning: 创建OSS存储桶失败: %v", err)
		} else {
			log.Printf("OSS存储桶检查/创建成功: %s", bucketName)
		}

		if len(config.GlobalConfig.OSS.PublicReadPrefixes) > 0 {
			if err := ossClient.SetPublicReadPrefixes(ctx, bucketName, config.GlobalConfig.OSS.PublicReadPrefixes); err != nil {
				log.Printf("Warning: 设置OSS桶公开读策略失败: %v", err)
			} else {
				log.Printf("OSS桶公开读策略设置成功: %v", config.GlobalConfig.OSS.PublicReadPrefixes)
			}
		}
	}

	if config.GlobalConfig.GraphDatabase.Enabled {
		neo4jClient, err := graph.NewNeo4jClient(graph.Neo4jConfig{
			URI:      config.GlobalConfig.GraphDatabase.Neo4j.URI,
			Username: config.GlobalConfig.GraphDatabase.Neo4j.Username,
			Password: config.GlobalConfig.GraphDatabase.Neo4j.Password,
			Database: config.GlobalConfig.GraphDatabase.Neo4j.Database,
		})
		if err != nil {
			log.Printf("Neo4j projection unavailable; SQL remains authoritative: %v", err)
		} else {
			defer neo4jClient.Close()
			if err := models.EnqueueKnowledgeProjection(models.DB); err != nil {
				log.Fatalf("queue graph projection: %v", err)
			}
			stopProjection := graph.StartKnowledgeProjection(models.DB, neo4jClient)
			defer stopProjection()
		}
	}

	// 设置Gin运行模式
	gin.SetMode(config.GlobalConfig.Server.Mode)

	// 创建路由引擎
	r := gin.Default()
	if err := r.SetTrustedProxies(config.GlobalConfig.Server.TrustedProxies); err != nil {
		log.Fatal(err)
	}

	// 自定义模板函数 - 注意要放在加载模板前面
	r.SetFuncMap(template.FuncMap{
		"UnixToTime": UnixToTime,
	})

	// 初始化路由
	stopWorker := routers.RoutersInit(r, ossClient)

	// 启动服务器
	serverAddr := config.GlobalConfig.GetServerAddr()
	log.Printf("服务器启动在端口: %s", serverAddr)
	server := &http.Server{
		Addr: serverAddr, Handler: r,
		ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 30 * time.Second,
		WriteTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second,
		MaxHeaderBytes: 1 << 20,
	}
	stopSignal, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	serverError := make(chan error, 1)
	go func() { serverError <- server.ListenAndServe() }()
	select {
	case <-stopSignal.Done():
	case err := <-serverError:
		if !errors.Is(err, http.ErrServerClosed) {
			log.Printf("服务器停止: %v", err)
		}
	}
	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancelShutdown()
	if err := server.Shutdown(shutdownCtx); err != nil {
		log.Printf("HTTP关闭失败: %v", err)
	}
	if err := stopWorker(shutdownCtx); err != nil {
		log.Printf("评测任务停止失败: %v", err)
	}
}
