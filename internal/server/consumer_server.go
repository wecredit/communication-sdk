package server

import (
	"fmt"
	"log"
	"net"

	"github.com/gin-gonic/gin"
	"github.com/wecredit/communication-sdk/config"
	"github.com/wecredit/communication-sdk/cron"
	"github.com/wecredit/communication-sdk/health"
	push "github.com/wecredit/communication-sdk/internal/channels/push"
	"github.com/wecredit/communication-sdk/internal/database"
	"github.com/wecredit/communication-sdk/internal/handlers"
	"github.com/wecredit/communication-sdk/internal/middleware"
	apiServices "github.com/wecredit/communication-sdk/internal/services/apiServices"
	services "github.com/wecredit/communication-sdk/internal/services/consumerServices"
	"github.com/wecredit/communication-sdk/internal/services/monitoring"
	"github.com/wecredit/communication-sdk/sdk/utils"
)

func GetLocalIP() string {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		log.Printf("Error getting IP address: %v", err)
		return "unknown"
	}

	for _, addr := range addrs {
		// Skip loopback and check for IPNet type
		if ipNet, ok := addr.(*net.IPNet); ok && !ipNet.IP.IsLoopback() {
			// Return the first non-loopback IPv4 address
			if ipNet.IP.To4() != nil {
				return ipNet.IP.String()
			}
		}
	}
	return "not found"
}

func StartConsumer(port string) {
	monitoring.Init()
	if err := push.Init(config.Configs); err != nil {
		utils.Error(fmt.Errorf("failed to initialize PUSH service: %w", err))
	} else {
		// Positive deploy signal: config JSON + Redis claims ready.
		// Firebase SA file is opened only on first FCM send (credentialsFile path).
		utils.Info("PUSH service initialized")
	}

	go services.ConsumerService(config.Configs.AwsQueueUrl)
	go cron.StartMidnightResetCron()
	go cron.StartWhatsappTemplateCategorySyncCron()
	utils.Debug(fmt.Sprintf("Starting Consumer Server on port %s", port))

	// Set up Gin router
	r := gin.Default()

	r.GET("/health", health.HealthCheckHandler(port))

	adminBasicAuth, err := middleware.NewAdminBasicAuth(config.Configs.CommAdminUsername, config.Configs.CommAdminPassword)
	if err != nil {
		log.Fatalf("Failed to configure communication admin authentication: %v", err)
	}
	commScopeConfig := middleware.NewCommScopeConfig(config.Configs.CommSuperAdminRoles, config.Configs.CommClientRolePrefix)
	commAdminScope, err := middleware.NewCommAdminScopeMiddleware(commScopeConfig, config.Configs.CommIdentitySecret)
	if err != nil {
		log.Fatalf("Failed to configure communication admin scope: %v", err)
	}
	admin := r.Group("")
	admin.Use(adminBasicAuth)
	admin.Use(commAdminScope)
	admin.Use(middleware.EnforceProcessOwnerReadOnly)

	healthAdmin := r.Group("")
	healthAdmin.Use(adminBasicAuth)
	healthAdmin.Use(commAdminScope)
	templateHandler := handlers.NewTemplateHandler(apiServices.NewTemplateService(database.DBtechRead, database.DBtechWrite))
	healthAdmin.GET("/templates/health/summary", templateHandler.GetWhatsappTemplateHealthSummary)
	healthAdmin.GET("/templates/health/templates", templateHandler.ListWhatsappTemplateHealthTemplates)
	healthAdmin.GET("/templates/health/changes", templateHandler.ListWhatsappTemplateHealthChanges)

	vendorHandler := handlers.NewVendorHandler(apiServices.NewVendorService(database.DBtechRead)) // Create handler for vendors passing them database object
	vendors := r.Group("/vendors")
	{
		vendors.GET("/", vendorHandler.GetVendors) // endpoint:- /vendors; filter: ?channel=WHATSAPP
		vendors.POST("/add-vendor", vendorHandler.AddVendor)
		vendors.PUT("/:name/:channel", vendorHandler.UpdateVendorByNameAndChannel)
		vendors.GET("/id/:id", vendorHandler.GetVendorByID) // endpoint:- /vendors/{id};
		vendors.DELETE("/id/:id", vendorHandler.DeleteVendor)
	}

	clientHandler := handlers.NewClientHandler(apiServices.NewClientService(database.DBtechRead)) // Create handler for vendors passing them database object
	clients := r.Group("/clients")
	{
		clients.GET("/", clientHandler.GetClients)
		clients.POST("/add-client", clientHandler.AddClient)
		clients.PUT("/:name/:channel", clientHandler.UpdateClientByNameAndChannel)
		clients.GET("/id/:id", clientHandler.GetClientByID)
		clients.DELETE("/id/:id", clientHandler.DeleteClient)
		clients.POST("/validate-client", clientHandler.ValidateClient)
	}

	templates := admin.Group("/templates")
	{
		templates.GET("/", templateHandler.GetTemplates)
		templates.GET("/processes", templateHandler.ListTemplateProcesses)
		templates.POST("/add-template", templateHandler.AddTemplate)
		templates.POST("/bulk-import", templateHandler.BulkImportTemplates)
		templates.PUT("/active-state", templateHandler.SetTemplatesActive)
		templates.PUT("/id/:id", templateHandler.UpdateTemplateById)
		templates.GET("/id/:id", templateHandler.GetTemplateByID)
		templates.DELETE("/id/:id", templateHandler.DeleteTemplate)
	}

	stageConfigurationHandler := handlers.NewStageConfigurationHandler(apiServices.NewStageConfigurationService(database.DBtechRead, database.DBtechWrite))
	stageConfigurations := admin.Group("/stage-configurations")
	{
		stageConfigurations.POST("", stageConfigurationHandler.Create)
		stageConfigurations.PUT("/lender-schedule/id/:id", stageConfigurationHandler.Update)
	}
	lenderSchedules := admin.Group("/lender-schedules")
	{
		lenderSchedules.GET("", stageConfigurationHandler.ListLenderSchedules)
		lenderSchedules.GET("/id/:id", stageConfigurationHandler.GetLenderSchedule)
		lenderSchedules.DELETE("/id/:id", stageConfigurationHandler.DeleteLenderSchedule)
	}
	stageMappings := admin.Group("/stage-mappings")
	{
		stageMappings.GET("", stageConfigurationHandler.ListStageMappings)
		stageMappings.DELETE("/id/:id", stageConfigurationHandler.DeleteStageMapping)
	}

	csvFallbackHandler := handlers.NewCsvWhatsappFallbackHandler()
	csvFallback := admin.Group("/csv-whatsapp-fallback")
	{
		csvFallback.POST("/uploads", csvFallbackHandler.CreateUpload)
		csvFallback.POST("/jobs", csvFallbackHandler.StartJob)
		csvFallback.GET("/jobs", csvFallbackHandler.GetJob)
		csvFallback.POST("/jobs/pause", csvFallbackHandler.PauseJob)
		csvFallback.POST("/jobs/resume", csvFallbackHandler.ResumeJob)
	}

	// Lane-aware CSV Marketing-bypass (WeCredit WA/SMS, Trustfin WA, ZapCash WA/RCS/PUSH/IVR).
	multiCsvHandler := handlers.NewCsvFallbackHandler()
	admin.GET("/csv-fallback/lanes", multiCsvHandler.ListLanes)
	multiCsv := admin.Group("/csv-fallback/:lane")
	{
		multiCsv.POST("/uploads", multiCsvHandler.CreateUpload)
		multiCsv.POST("/jobs", multiCsvHandler.StartJob)
		multiCsv.GET("/jobs", multiCsvHandler.GetJob)
		multiCsv.POST("/jobs/pause", multiCsvHandler.PauseJob)
		multiCsv.POST("/jobs/resume", multiCsvHandler.ResumeJob)
	}

	// if err := r.Run(":" + port); err != nil {
	if err := r.Run("0.0.0.0:" + port); err != nil {
		log.Fatalf("Failed to start server: %v", err)
	}
}
