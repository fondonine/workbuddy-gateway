package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"path/filepath"
	"sync"
	"time"
)

const manualCheckinTimeout = 30 * time.Second

var manualCheckinRunning sync.Mutex

type manualCheckinTarget struct {
	target checkinTarget
	path   string
	name   string
}

type manualCheckinResult struct {
	File     string `json:"file"`
	Nickname string `json:"nickname"`
	Status   string `json:"status"`
	Message  string `json:"message,omitempty"`
}

type manualCheckinBegin int

const (
	manualCheckinReady manualCheckinBegin = iota
	manualCheckinAlready
	manualCheckinBlocked
)

// 只读取当前账号池快照；网络请求期间不持有账号锁。
func snapshotManualCheckinTargets() []manualCheckinTarget {
	accountMu.Lock()
	defer accountMu.Unlock()
	items := make([]manualCheckinTarget, 0, len(accounts))
	for _, acc := range accounts {
		if acc == nil {
			continue
		}
		item := manualCheckinTarget{target: checkinTargetLocked(acc), path: acc.Path, name: acc.Nickname}
		if acc.Auth != nil && acc.Auth.Account.Nickname != "" {
			item.name = acc.Auth.Account.Nickname
		}
		if item.name == "" {
			item.name = filepath.Base(item.path)
		}
		items = append(items, item)
	}
	return items
}

func handleWebUICheckinAll(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "一键签到仅支持 POST")
		return
	}
	if !manualCheckinRunning.TryLock() {
		writeJSONError(w, http.StatusConflict, "已有签到任务正在进行，请稍候")
		return
	}
	defer manualCheckinRunning.Unlock()

	trace := debugTraceID(r)
	now := time.Now()
	targets := snapshotManualCheckinTargets()
	results := make([]manualCheckinResult, 0, len(targets))
	summary := map[string]int{"total": len(targets), "success": 0, "already": 0, "failed": 0, "skipped": 0}
	for _, item := range targets {
		status, message := runManualCheckin(item)
		results = append(results, manualCheckinResult{
			File: filepath.Base(item.path), Nickname: item.name, Status: status, Message: message,
		})
		switch status {
		case "success":
			summary["success"]++
		case "already":
			summary["already"]++
		case "failed":
			summary["failed"]++
		default:
			summary["skipped"]++
		}
	}
	// 一键签到完成后立即刷新额度：后台额度扫描默认 5 分钟一轮，
	// 若只等下一轮，页面会显示签到成功但额度还是旧值。
	quotaRefreshed := 0
	if summary["success"]+summary["already"] > 0 {
		quotaRefreshed = refreshCheckinQuotas(targets)
	}
	log.Printf("[一键签到] traceId=%s 结果=完成 账号数=%d 成功=%d 已签=%d 失败=%d 跳过=%d 额度已刷新=%d",
		trace, len(targets), summary["success"], summary["already"], summary["failed"], summary["skipped"], quotaRefreshed)
	writeAdminData(w, r, map[string]any{
		"ok": true, "date": checkinDay(now), "at": now.Unix(),
		"summary": summary, "results": results, "quotaRefreshed": quotaRefreshed,
		"note": "仅对国内个人账号发起签到；签到后立即刷新额度。已签账号不重复请求，失败原因见对应 TraceID 日志。",
	})
}

// refreshCheckinQuotas 并行刷新参与签到的账号额度，并写一次状态快照。
// 单个账号失败不影响其他账号，也不把签到结果改成失败。
func refreshCheckinQuotas(targets []manualCheckinTarget) int {
	var wg sync.WaitGroup
	var mu sync.Mutex
	refreshed := 0
	for _, item := range targets {
		if item.target.account == nil || !item.target.eligible {
			continue
		}
		wg.Add(1)
		go func(acc *Account) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			if err := refreshAccountQuota(ctx, acc); err != nil {
				log.Printf("[一键签到] 阶段=额度刷新 账号=%s 结果=失败 说明=保留旧额度，不影响签到状态: %v",
					filepath.Base(acc.Path), err)
				return
			}
			mu.Lock()
			refreshed++
			mu.Unlock()
		}(item.target.account)
	}
	wg.Wait()
	if refreshed > 0 {
		if err := writeStatusSnapshot(); err != nil {
			log.Printf("[一键签到] 阶段=写入状态快照 结果=失败 说明=页面将在下一轮轮询重试: %v", err)
		}
	}
	return refreshed
}

func runManualCheckin(item manualCheckinTarget) (string, string) {
	if !item.target.supported {
		return "skipped", "国际站或企业账号不参与个人签到"
	}
	if !item.target.eligible {
		return "skipped", "账号已停用或凭据不可用"
	}
	trace := newTraceID()
	switch dailyCheckins.beginManual(item.target, trace, time.Now()) {
	case manualCheckinAlready:
		return "already", "北京时间今天已签到"
	case manualCheckinBlocked:
		return "failed", "签到状态文件不可用；未发送请求"
	}

	status, err := performManualCheckin(item.target.account, trace)
	if err != nil && manualCheckinNeedsRefresh(err) {
		log.Printf("[一键签到] traceId=%s 阶段=令牌续期 说明=上游拒绝当前 Token，刷新后再试一次", trace)
		if refreshErr := refreshAccountToken(item.target.account, "一键签到"); refreshErr != nil {
			message := "Token 续期失败；详见对应 TraceID 日志"
			dailyCheckins.finishManual(item.target, "failed", message, trace, time.Now())
			return "failed", message
		}
		status, err = performManualCheckin(item.target.account, trace)
	}
	switch status {
	case "ok":
		dailyCheckins.finishManual(item.target, "success", "一键签到成功", trace, time.Now())
		return "success", "签到成功"
	case "already":
		dailyCheckins.finishManual(item.target, "success", "北京时间今天已签到", trace, time.Now())
		return "already", "北京时间今天已签到"
	case "global_skipped":
		dailyCheckins.finishManual(item.target, "skipped", "国际站账号不参与个人签到", trace, time.Now())
		return "skipped", "国际站账号不参与个人签到"
	case "enterprise_skipped":
		dailyCheckins.finishManual(item.target, "skipped", "企业账号不参与个人签到", trace, time.Now())
		return "skipped", "企业账号不参与个人签到"
	case "skipped":
		dailyCheckins.finishManual(item.target, "skipped", "账号状态已变化；未发送签到", trace, time.Now())
		return "skipped", "账号状态已变化；未发送签到"
	default:
		message := safeCheckinFailure(err)
		dailyCheckins.finishManual(item.target, "failed", message, trace, time.Now())
		return "failed", message
	}
}

func performManualCheckin(acc *Account, trace string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), manualCheckinTimeout)
	defer cancel()
	return checkinAccountWithTrace(ctx, acc, trace)
}

func manualCheckinNeedsRefresh(err error) bool {
	var requestErr checkinRequestError
	return errors.As(err, &requestErr) &&
		(requestErr.status == http.StatusUnauthorized || requestErr.status == http.StatusForbidden)
}

func (s *dailyCheckinScheduler) beginManual(target checkinTarget, trace string, now time.Time) manualCheckinBegin {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadLocked()
	if s.blocked {
		return manualCheckinBlocked
	}
	day := checkinDay(now)
	if s.doc.Date > day {
		return manualCheckinBlocked
	}
	if s.doc.Date != day {
		s.doc = checkinDocument{Schema: 1, Date: day, Plans: map[string]*checkinRecord{}}
	}
	p := s.doc.Plans[target.key]
	if p != nil && p.Status == "success" {
		return manualCheckinAlready
	}
	if p == nil {
		start, retry, _ := checkinWindows(now)
		p = &checkinRecord{
			FirstAt: start.Add(time.Second).UnixMilli(),
			RetryAt: retry.Add(time.Second).UnixMilli(),
			Status:  "pending",
		}
		s.doc.Plans[target.key] = p
	}
	p.Status = "running"
	p.Message = "手动签到进行中"
	p.LastAt = now.UnixMilli()
	if p.Attempts == 0 {
		p.Attempts = 1
	}
	s.saveLocked(trace)
	return manualCheckinReady
}

func (s *dailyCheckinScheduler) finishManual(target checkinTarget, status, message, trace string, now time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadLocked()
	if s.blocked || s.doc.Date != checkinDay(now) {
		return
	}
	p := s.doc.Plans[target.key]
	if p == nil {
		start, retry, _ := checkinWindows(now)
		p = &checkinRecord{
			FirstAt: start.Add(time.Second).UnixMilli(),
			RetryAt: retry.Add(time.Second).UnixMilli(),
			Status:  "pending",
		}
		s.doc.Plans[target.key] = p
	}
	if status != "success" && p.Status == "success" {
		return
	}
	switch status {
	case "success":
		p.Status = "success"
		p.Message = message
		if p.Attempts == 0 {
			p.Attempts = 1
		}
	case "failed":
		p.Status = "failed"
		p.Message = message
		if p.Attempts == 0 {
			p.Attempts = 1
		}
	case "skipped":
		p.Status = "missed"
		p.Message = message
	}
	p.LastAt = now.UnixMilli()
	s.saveLocked(trace)
}
