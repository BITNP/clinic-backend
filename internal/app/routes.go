package app

import (
	"context"

	"clinic-backend/internal/announcement"
	authhandler "clinic-backend/internal/auth/handler"
	"clinic-backend/internal/changes"
	confighandler "clinic-backend/internal/config/handler"
	journalhandler "clinic-backend/internal/journal/handler"
	"clinic-backend/internal/legacy"
	llmhandler "clinic-backend/internal/llm/handler"
	"clinic-backend/internal/multimeter"
	recordhandler "clinic-backend/internal/record/handler"
	roomhandler "clinic-backend/internal/room/handler"
	schedulinghandler "clinic-backend/internal/scheduling/handler"
	staffhandler "clinic-backend/internal/staff/handler"

	"github.com/gin-gonic/gin"
	"github.com/redis/go-redis/v9"
)

// RouterConfig contains the handlers and shared dependencies used to build the
// HTTP route tree.
type RouterConfig struct {
	AnnouncementH        *announcement.AnnouncementHandler
	ServiceDateH         *schedulinghandler.ServiceDateHandler
	CampusH              *roomhandler.CampusHandler
	UserTicketBanH       *recordhandler.UserTicketBanHandler
	RoomH                *roomhandler.RoomHandler
	ConfigH              *confighandler.ConfigHandler
	LLMH                 *llmhandler.Handler
	JournalH             *journalhandler.Handler
	StaffH               *staffhandler.StaffHandler
	WorkScheduleH        *schedulinghandler.WorkScheduleHandler
	AdminRecordH         *recordhandler.AdminRecordHandler
	TicketH              *recordhandler.TicketHandler
	PhotoH               *recordhandler.PhotoHandler
	MultimeterH          *multimeter.Handler
	LegacyH              *legacy.LegacyHandler
	CASHandler           *authhandler.CASAuthHandler
	UserH                *authhandler.UserHandler
	SyncH                *changes.SyncHandler
	AdminAuth            gin.HandlerFunc
	OptionalAuth         gin.HandlerFunc
	ClientAuth           gin.HandlerFunc
	SyncSvc              *changes.SyncService
	RedisClient          *redis.Client
	DatabaseHealth       DatabaseHealthCheck
	Infrastructure       func() (InfrastructureStatus, bool)
	DingTalkStatus       func() DingTalkStatus
	DingTalkTokenAcquire func(context.Context) error
	MonitorToken         string
}

// NewRouter builds the backend HTTP route tree from cfg.
func NewRouter(cfg RouterConfig) *gin.Engine {
	return routeHandlers{
		announcementH:        cfg.AnnouncementH,
		serviceDateH:         cfg.ServiceDateH,
		campusH:              cfg.CampusH,
		userTicketBanH:       cfg.UserTicketBanH,
		roomH:                cfg.RoomH,
		configH:              cfg.ConfigH,
		llmH:                 cfg.LLMH,
		journalH:             cfg.JournalH,
		staffH:               cfg.StaffH,
		workScheduleH:        cfg.WorkScheduleH,
		adminRecordH:         cfg.AdminRecordH,
		ticketH:              cfg.TicketH,
		photoH:               cfg.PhotoH,
		multimeterH:          cfg.MultimeterH,
		legacyH:              cfg.LegacyH,
		casHandler:           cfg.CASHandler,
		userH:                cfg.UserH,
		syncH:                cfg.SyncH,
		adminAuth:            cfg.AdminAuth,
		optionalAuth:         cfg.OptionalAuth,
		clientAuth:           cfg.ClientAuth,
		syncSvc:              cfg.SyncSvc,
		redisClient:          cfg.RedisClient,
		databaseHealth:       cfg.DatabaseHealth,
		infrastructure:       cfg.Infrastructure,
		dingTalkStatus:       cfg.DingTalkStatus,
		dingTalkTokenAcquire: cfg.DingTalkTokenAcquire,
		monitorToken:         cfg.MonitorToken,
	}.router()
}

type routeHandlers struct {
	announcementH        *announcement.AnnouncementHandler
	serviceDateH         *schedulinghandler.ServiceDateHandler
	campusH              *roomhandler.CampusHandler
	userTicketBanH       *recordhandler.UserTicketBanHandler
	roomH                *roomhandler.RoomHandler
	configH              *confighandler.ConfigHandler
	llmH                 *llmhandler.Handler
	journalH             *journalhandler.Handler
	staffH               *staffhandler.StaffHandler
	workScheduleH        *schedulinghandler.WorkScheduleHandler
	adminRecordH         *recordhandler.AdminRecordHandler
	ticketH              *recordhandler.TicketHandler
	photoH               *recordhandler.PhotoHandler
	multimeterH          *multimeter.Handler
	legacyH              *legacy.LegacyHandler
	casHandler           *authhandler.CASAuthHandler
	userH                *authhandler.UserHandler
	syncH                *changes.SyncHandler
	adminAuth            gin.HandlerFunc
	optionalAuth         gin.HandlerFunc
	clientAuth           gin.HandlerFunc
	syncSvc              *changes.SyncService
	redisClient          *redis.Client
	databaseHealth       DatabaseHealthCheck
	infrastructure       func() (InfrastructureStatus, bool)
	dingTalkStatus       func() DingTalkStatus
	dingTalkTokenAcquire func(context.Context) error
	monitorToken         string
}

func (h routeHandlers) router() *gin.Engine {
	r := gin.Default()
	r.RedirectTrailingSlash = false

	// ── Health ────────────────────────────────────────────────────────────
	r.GET("/healthz", redisHealthHandler(h.redisClient, h.databaseHealth))
	r.GET("/api/admin/infrastructure", h.adminAuth, authhandler.RequireAdmin, infrastructureHandler(h.infrastructure))
	r.GET("/internal/infrastructure", monitorAuthentication(h.monitorToken), infrastructureHandler(h.infrastructure))
	r.GET("/api/admin/dingtalk/status", h.adminAuth, authhandler.RequireAdmin, dingTalkStatusHandler(h.dingTalkStatus))
	r.POST(
		"/api/admin/dingtalk/status/token",
		h.adminAuth,
		authhandler.RequireSuperAdmin,
		dingTalkTokenAcquireHandler(h.dingTalkTokenAcquire, h.dingTalkStatus),
	)

	// ── Multimeter downloads ──────────────────────────────────────────────
	r.GET("/api/downloads/stress-test-helper/download", h.multimeterH.Download)
	r.GET("/api/downloads/stress-test-helper/dxcompiler", h.multimeterH.DXCompilerDownload)

	// ── CAS login/logout ─────────────────────────────────────────────────
	r.GET("/login", h.casHandler.Login)
	r.GET("/logout", h.casHandler.Logout)

	// ── Admin: Announcements ──────────────────────────────────────────────
	// Staff and admin can read; admin only can write.
	annRead := r.Group("/api/admin/announcements")
	annRead.Use(h.adminAuth, authhandler.RequireStaff)
	{
		annRead.GET("", h.announcementH.List)
		annRead.GET("/:id", h.announcementH.Get)
	}
	annWrite := r.Group("/api/admin/announcements")
	annWrite.Use(h.adminAuth, authhandler.RequireAdmin, changes.SyncBumpMiddleware(h.syncSvc, changes.SyncGroupAnnouncement))
	{
		annWrite.POST("", h.announcementH.Create)
		annWrite.PUT("/:id", h.announcementH.Update)
		annWrite.DELETE("/:id", h.announcementH.Delete)
	}

	// ── Admin: Service Dates ──────────────────────────────────────────────
	sdRead := r.Group("/api/admin/service-dates")
	sdRead.Use(h.adminAuth, authhandler.RequireStaff)
	{
		sdRead.GET("", h.serviceDateH.ListUpcoming)
		sdRead.GET("/all", h.serviceDateH.ListAll)
		sdRead.GET("/:id", h.serviceDateH.Get)
	}
	sdWrite := r.Group("/api/admin/service-dates")
	sdWrite.Use(h.adminAuth, authhandler.RequireAdmin, changes.SyncBumpMiddleware(h.syncSvc, changes.SyncGroupServiceDate))
	{
		sdWrite.POST("", h.serviceDateH.Create)
		sdWrite.PUT("/:id", h.serviceDateH.Update)
		sdWrite.DELETE("/:id", h.serviceDateH.Delete)
	}

	// ── Admin: Campuses ───────────────────────────────────────────────────
	campusRead := r.Group("/api/admin/campuses")
	campusRead.Use(h.adminAuth, authhandler.RequireStaff)
	{
		campusRead.GET("", h.campusH.List)
		campusRead.GET("/:id/rooms", h.campusH.ListRooms)
		campusRead.GET("/:id", h.campusH.Get)
	}
	campusWrite := r.Group("/api/admin/campuses")
	campusWrite.Use(
		h.adminAuth,
		authhandler.RequireAdmin,
		changes.SyncBumpMiddleware(h.syncSvc, changes.SyncGroupRoom, changes.SyncGroupJournal),
	)
	{
		campusWrite.POST("", h.campusH.Create)
		campusWrite.PUT("/:id", h.campusH.Update)
		campusWrite.DELETE("/:id", h.campusH.Delete)
	}

	// ── Admin: User Ticket Bans ──────────────────────────────────────────
	// Staff can inspect booking restrictions; admin can change them.
	ticketBanRead := r.Group("/api/admin/user-ticket-bans")
	ticketBanRead.Use(h.adminAuth, authhandler.RequireStaff)
	{
		ticketBanRead.GET("", h.userTicketBanH.List)
		ticketBanRead.GET("/:id", h.userTicketBanH.Get)
	}
	ticketBanWrite := r.Group("/api/admin/user-ticket-bans")
	ticketBanWrite.Use(h.adminAuth, authhandler.RequireAdmin)
	{
		ticketBanWrite.POST("", h.userTicketBanH.Create)
		ticketBanWrite.PUT("/:id", h.userTicketBanH.Update)
		ticketBanWrite.DELETE("/:id", h.userTicketBanH.Delete)
	}

	// ── Admin: Rooms ──────────────────────────────────────────────────────
	roomRead := r.Group("/api/admin/rooms")
	roomRead.Use(h.adminAuth, authhandler.RequireStaff)
	{
		roomRead.GET("", h.roomH.List)
		roomRead.GET("/:id", h.roomH.Get)
	}
	roomWrite := r.Group("/api/admin/rooms")
	roomWrite.Use(h.adminAuth, authhandler.RequireAdmin, changes.SyncBumpMiddleware(h.syncSvc, changes.SyncGroupRoom))
	{
		roomWrite.POST("", h.roomH.Create)
		roomWrite.PUT("/:id", h.roomH.Update)
		roomWrite.DELETE("/:id", h.roomH.Delete)
	}

	// ── Admin: Configuration ──────────────────────────────────────────────
	// Configuration values are restricted to admins and superadmins.
	config := r.Group("/api/admin/config")
	config.Use(
		h.adminAuth,
		authhandler.RequireAdmin,
		changes.SyncBumpMiddleware(h.syncSvc, changes.SyncGroupConfig, changes.SyncGroupJournal),
	)
	{
		config.GET("", h.configH.ListCatalog)

		config.GET("/groups/:id", h.configH.GetGroup)
		config.POST("/groups", h.configH.CreateGroup)
		config.PUT("/groups/:id", h.configH.UpdateGroup)
		config.DELETE("/groups/:id", h.configH.DeleteGroup)

		config.GET("/items/:id", h.configH.GetItem)
		config.POST("/items", h.configH.CreateItem)
		config.PUT("/items/:id", h.configH.UpdateItem)
		config.DELETE("/items/:id", h.configH.DeleteItem)
	}

	// ── Admin: LLM model pool ─────────────────────────────────────────────
	// Model credentials and consumer policies are superadmin-only.
	llm := r.Group("/api/admin/llm")
	llm.Use(
		h.adminAuth,
		authhandler.RequireSuperAdmin,
		changes.SyncBumpMiddleware(h.syncSvc, changes.SyncGroupModel),
	)
	{
		llm.GET("/pool", h.llmH.GetPool)
		llm.POST("/models", h.llmH.CreateModel)
		llm.PUT("/models/:id", h.llmH.UpdateModel)
		llm.DELETE("/models/:id", h.llmH.DeleteModel)
		llm.PUT("/policies/:consumer", h.llmH.ReplacePolicy)
	}

	// ── Admin: Business Journal ───────────────────────────────────────────
	journalRead := r.Group("/api/admin/journal")
	journalRead.Use(h.adminAuth, authhandler.RequireAdmin)
	{
		journalRead.GET("", h.journalH.List)
		journalRead.GET("/entity-kinds", h.journalH.ListEntityKinds)
	}

	// ── Admin: Records (staff can read and perform site operations) ───────
	records := r.Group("/api/admin/records")
	records.Use(
		h.adminAuth,
		authhandler.RequireStaff,
		changes.SyncBumpMiddleware(h.syncSvc, changes.SyncGroupRecord, changes.SyncGroupJournal),
	)
	{
		records.GET("", h.adminRecordH.List)
		records.GET("/:id", h.adminRecordH.Get)
		records.PUT("/:id", h.adminRecordH.Update)
		records.GET("/:id/photos", h.photoH.List)
		records.GET("/:id/photos/:position", h.photoH.Get)
		records.POST("/:id/photos", h.photoH.Create)
		records.PUT("/:id/photos/order", h.photoH.Reorder)
		records.PUT("/:id/photos/:position", h.photoH.Replace)
		records.DELETE("/:id/photos/:position", h.photoH.Delete)
		records.POST("/:id/arrive", h.adminRecordH.Arrive)
		records.POST("/:id/in-progress", h.adminRecordH.InProgress)
		records.POST("/:id/complete", h.adminRecordH.Complete)
		records.POST("/:id/refer", h.adminRecordH.Refer)
		records.POST("/:id/no-show", h.adminRecordH.NoShow)
		records.POST("/:id/revert", h.adminRecordH.Revert)
	}
	// ── Admin: Records (admin only — approve / reject) ────────────────────
	recordsAdmin := r.Group("/api/admin/records")
	recordsAdmin.Use(
		h.adminAuth,
		authhandler.RequireAdmin,
		changes.SyncBumpMiddleware(h.syncSvc, changes.SyncGroupRecord, changes.SyncGroupJournal),
	)
	{
		recordsAdmin.POST("/:id/confirm", h.adminRecordH.Confirm)
		recordsAdmin.POST("/:id/reject", h.adminRecordH.Reject)
	}

	// ── Admin: Staff Management (admin only) ──────────────────────────────
	staffAdm := r.Group("/api/admin/staff")
	staffAdm.Use(h.adminAuth, authhandler.RequireAdmin, changes.SyncBumpMiddleware(h.syncSvc, changes.SyncGroupStaff))
	{
		staffAdm.GET("", h.staffH.List)
		staffAdm.GET("/:id", h.staffH.Get)
		staffAdm.POST("", h.staffH.Create)
		staffAdm.PUT("/:id", h.staffH.Update)
		staffAdm.DELETE("/:id", h.staffH.Delete)
	}

	// ── Admin: Work Schedules ─────────────────────────────────────────────
	wsRead := r.Group("/api/admin/work-schedules")
	wsRead.Use(h.adminAuth, authhandler.RequireStaff)
	{
		wsRead.GET("", h.workScheduleH.List)
		wsRead.GET("/:id", h.workScheduleH.Get)
	}
	wsWrite := r.Group("/api/admin/work-schedules")
	wsWrite.Use(h.adminAuth, authhandler.RequireAdmin, changes.SyncBumpMiddleware(h.syncSvc, changes.SyncGroupWorkSchedule))
	{
		wsWrite.GET("/all", h.workScheduleH.ListAll)
		wsWrite.GET("/service-availability", h.workScheduleH.ServiceAvailability)
		wsWrite.POST("", h.workScheduleH.Create)
		wsWrite.PUT("/:id", h.workScheduleH.Update)
		wsWrite.DELETE("/:id", h.workScheduleH.Delete)
		wsWrite.GET("/:id/staff", h.workScheduleH.ListStaff)
		wsWrite.POST("/:id/staff", h.workScheduleH.AddStaff)
		wsWrite.DELETE("/:id/staff", h.workScheduleH.RemoveStaff)
		wsWrite.GET("/:id/valid-staff", h.workScheduleH.ListValidStaff)
		wsWrite.PUT("/:id/weekdays", h.workScheduleH.UpdateWeekday)
	}

	// ── Client routes (API-key signature middleware). ─────────────────────
	client := r.Group("/api/announcements")
	client.Use(h.clientAuth)
	{
		client.GET("", h.announcementH.List)
		client.GET("/:id", h.announcementH.Get)
	}
	serviceDateClient := r.Group("/api/service-dates")
	serviceDateClient.Use(h.clientAuth)
	{
		serviceDateClient.GET("", h.serviceDateH.List)
		serviceDateClient.GET("/:id", h.serviceDateH.Get)
	}
	campusClient := r.Group("/api/campuses")
	campusClient.Use(h.clientAuth)
	{
		campusClient.GET("", h.campusH.List)
		campusClient.GET("/:id/rooms", h.campusH.ListClientRooms)
	}
	roomClient := r.Group("/api/rooms")
	roomClient.Use(h.clientAuth)
	{
		roomClient.GET("", h.roomH.List)
		roomClient.GET("/:id", h.roomH.Get)
	}

	// ── Ticket routes (client) ────────────────────────────────────────────
	ticket := r.Group("/api/tickets")
	ticket.Use(h.clientAuth, changes.SyncBumpMiddleware(h.syncSvc, changes.SyncGroupRecord))
	{
		ticket.GET("", h.ticketH.List)
		ticket.POST("", h.ticketH.Create)
		ticket.GET("/ban-status", h.userTicketBanH.BanStatus)
		ticket.GET("/working", h.ticketH.Working)
		ticket.GET("/finished", h.ticketH.Finished)
		ticket.GET("/:id", h.ticketH.Get)
		ticket.PUT("/:id", h.ticketH.Update)
		ticket.PATCH("/:id", h.ticketH.Update)
		ticket.DELETE("/:id", h.ticketH.Delete)
	}

	// ── Legacy customer endpoints (old Django shapes) ─────────────────────
	// TOS — returns {"content": ...} matching Django's /api/announcement/toc/
	r.GET("/api/announcement/toc", h.legacyH.TOS)
	r.GET("/api/announcement/toc/", h.legacyH.TOS)

	// /api/wechat — ticket lifecycle in old Django DRF shape (int status,
	// {count,next,previous,results} pagination, /api/wechat/{id}/ url).
	wechat := r.Group("/api/wechat")
	wechat.Use(h.clientAuth, changes.SyncBumpMiddleware(h.syncSvc, changes.SyncGroupRecord))
	{
		wechat.GET("", h.legacyH.ListRecords)
		wechat.GET("/", h.legacyH.ListRecords)
		wechat.POST("", h.legacyH.CreateRecord)
		wechat.POST("/", h.legacyH.CreateRecord)
		wechat.GET("/working", h.legacyH.WorkingRecord)
		wechat.GET("/working/", h.legacyH.WorkingRecord)
		wechat.GET("/finished", h.legacyH.FinishRecords)
		wechat.GET("/finished/", h.legacyH.FinishRecords)
		wechat.GET("/finish", h.legacyH.FinishRecords)
		wechat.GET("/finish/", h.legacyH.FinishRecords)
		wechat.GET("/:id", h.legacyH.GetRecord)
		wechat.GET("/:id/", h.legacyH.GetRecord)
		wechat.PUT("/:id", h.legacyH.UpdateRecord)
		wechat.PUT("/:id/", h.legacyH.UpdateRecord)
		wechat.PATCH("/:id", h.legacyH.UpdateRecord)
		wechat.PATCH("/:id/", h.legacyH.UpdateRecord)
		wechat.DELETE("/:id", h.legacyH.DeleteRecord)
		wechat.DELETE("/:id/", h.legacyH.DeleteRecord)
	}

	// /api/campus/ — plain array [{name, address}]
	campus := r.Group("/api/campus")
	campus.Use(h.clientAuth)
	{
		campus.GET("", h.legacyH.ListCampus)
		campus.GET("/", h.legacyH.ListCampus)
	}

	// /api/date/ — plain array of service dates with room name & count
	sd := r.Group("/api/date")
	sd.Use(h.clientAuth)
	{
		sd.GET("", h.legacyH.ListDates)
		sd.GET("/", h.legacyH.ListDates)
		sd.GET("/all", h.legacyH.ListAllDates)
		sd.GET("/all/", h.legacyH.ListAllDates)
	}

	// /api/announcement/ — plain array of active announcements
	ann := r.Group("/api/announcement")
	ann.Use(h.clientAuth)
	{
		ann.GET("", h.legacyH.ListAnnouncements)
		ann.GET("/", h.legacyH.ListAnnouncements)
	}

	// ── Sync counters ─────────────────────────────────────────────────────
	// Clients poll these and refresh when a group's counter differs from the
	// value they last saw. Both URLs are public; the admin-prefixed path is
	// retained for compatibility with existing clients.
	r.GET("/api/admin/sync", h.syncH.Get)
	r.GET("/api/admin/sync/config", h.syncH.GetConfig)
	r.GET("/api/sync", h.syncH.Get)
	r.GET("/api/sync/config", h.syncH.GetConfig)

	// ── User endpoints ────────────────────────────────────────────────────
	r.GET("/api/user", h.adminAuth, h.userH.Current)
	r.GET("/api/user/", h.adminAuth, h.userH.Current)
	r.GET("/api/users/me", h.optionalAuth, h.userH.Me)
	r.GET("/api/users/me/", h.optionalAuth, h.userH.Me)

	return r
}
