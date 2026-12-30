package cron

import (
	"fmt"
	"sync/atomic"
	"time"

	"github.com/robfig/cron/v3"
	"github.com/wecredit/communication-sdk/internal/services/templateCategorySync"
	"github.com/wecredit/communication-sdk/sdk/utils"
)

// templateCategorySyncRunning skips a tick if the previous sync in this process is still running.
var templateCategorySyncRunning atomic.Bool

// StartWhatsappTemplateCategorySyncCron ports hermis Times/Pinnacle category checkers
// onto TemplateDetails (every 15m from 08:00 through 21:30 IST).
func StartWhatsappTemplateCategorySyncCron() {
	ist, err := time.LoadLocation("Asia/Kolkata")
	if err != nil {
		utils.Error(fmt.Errorf("template category sync: load IST: %v", err))
		return
	}

	c := cron.New(cron.WithLocation(ist))
	runSync := func() {
		if !templateCategorySyncRunning.CompareAndSwap(false, true) {
			utils.Info("WhatsApp template category sync skipped: previous run still in progress")
			return
		}

		defer templateCategorySyncRunning.Store(false)

		utils.Info("WhatsApp template category sync starting")
		if err := templateCategorySync.SyncTimesAndPinnacle(); err != nil {
			utils.Error(fmt.Errorf("WhatsApp template category sync failed: %v", err))
			return
		}
		utils.Info("WhatsApp template category sync finished")
	}

	for _, schedule := range []string{"*/15 8-20 * * *", "0,15,30 21 * * *"} {
		if _, err := c.AddFunc(schedule, runSync); err != nil {
			utils.Error(fmt.Errorf("schedule WhatsApp template category sync: %v", err))
			return
		}
	}

	c.Start()
	utils.Info("WhatsApp template category sync cron scheduled (every 15 minutes from 08:00 through 21:30 IST)")
}
