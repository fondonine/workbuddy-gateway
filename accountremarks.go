package main

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"unicode/utf8"
)

// 备注单独存放，避免凭据刷新/重新登录重写凭据文件时丢失。
const (
	accountRemarksFile    = "account-remarks.json"
	accountRemarkMaxRunes = 120
)

var accountRemarksCache struct {
	sync.Mutex
	fingerprint string
	values      map[string]string
}

// loadAccountRemarksLocked 按文件内容哈希惰性重载，手工编辑后无需重启。
// 不用 mtime+size：Windows 时间精度有限，同长度快速改写可能检测不到。
// 调用方必须持有 accountRemarksCache.Mutex。
func loadAccountRemarksLocked() map[string]string {
	data, err := os.ReadFile(accountRemarksFile)
	if err != nil {
		accountRemarksCache.values = map[string]string{}
		accountRemarksCache.fingerprint = ""
		if !errors.Is(err, os.ErrNotExist) {
			log.Printf("[账号备注] 阶段=读取 结果=失败 说明=按空备注继续，不影响账号调度: %v", err)
		}
		return accountRemarksCache.values
	}
	fingerprint := fmt.Sprintf("%x", sha256.Sum256(data))
	if accountRemarksCache.values != nil && fingerprint == accountRemarksCache.fingerprint {
		return accountRemarksCache.values
	}
	values := map[string]string{}
	if len(data) > 0 {
		if err := json.Unmarshal(data, &values); err != nil {
			log.Printf("[账号备注] 阶段=解析 结果=失败 说明=保留空备注，不覆盖原文件: %v", err)
			values = map[string]string{}
		}
	}
	clean := make(map[string]string, len(values))
	for target, remark := range values {
		target = strings.TrimSpace(target)
		remark = strings.TrimSpace(remark)
		if target == "" || remark == "" {
			continue
		}
		if utf8.RuneCountInString(remark) > accountRemarkMaxRunes {
			remark = string([]rune(remark)[:accountRemarkMaxRunes])
		}
		clean[target] = remark
	}
	accountRemarksCache.values = clean
	accountRemarksCache.fingerprint = fingerprint
	return clean
}

func accountRemarkMap() map[string]string {
	accountRemarksCache.Lock()
	defer accountRemarksCache.Unlock()
	values := loadAccountRemarksLocked()
	out := make(map[string]string, len(values))
	for target, remark := range values {
		out[target] = remark
	}
	return out
}

func setAccountRemark(target, remark string) error {
	accountRemarksCache.Lock()
	defer accountRemarksCache.Unlock()
	values := make(map[string]string, len(loadAccountRemarksLocked())+1)
	for path, text := range accountRemarksCache.values {
		values[path] = text
	}
	if remark == "" {
		delete(values, target)
	} else {
		values[target] = remark
	}
	data, err := json.MarshalIndent(values, "", "  ")
	if err != nil {
		return err
	}
	tmp := accountRemarksFile + ".tmp"
	if err := os.WriteFile(tmp, append(data, '\n'), 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, accountRemarksFile); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	if data, err = os.ReadFile(accountRemarksFile); err != nil {
		return err
	}
	accountRemarksCache.values = values
	accountRemarksCache.fingerprint = fmt.Sprintf("%x", sha256.Sum256(data))
	return nil
}

func accountExists(target string) bool {
	accountMu.Lock()
	defer accountMu.Unlock()
	for _, acc := range accounts {
		if acc != nil && acc.Path == target {
			return true
		}
	}
	return false
}

func handleWebUIAccountRemark(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeJSONError(w, http.StatusMethodNotAllowed, "账号备注仅支持 POST")
		return
	}
	var input struct {
		Target string `json:"target"`
		Remark string `json:"remark"`
	}
	if err := decodeAdminJSON(w, r, &input); err != nil {
		writeJSONError(w, http.StatusBadRequest, "备注请求必须是合法 JSON")
		return
	}
	target := strings.TrimSpace(input.Target)
	remark := strings.TrimSpace(input.Remark)
	if target == "" {
		writeJSONError(w, http.StatusBadRequest, "必须提供 credential 文件名")
		return
	}
	if utf8.RuneCountInString(remark) > accountRemarkMaxRunes {
		writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("备注最多 %d 个字符", accountRemarkMaxRunes))
		return
	}
	if !accountExists(target) {
		writeJSONError(w, http.StatusBadRequest, "账号不存在或已移出账号池")
		return
	}
	trace := debugTraceID(r)
	if err := setAccountRemark(target, remark); err != nil {
		log.Printf("[账号备注] traceId=%s 结果=失败 账号=%q 说明=未更新备注，原文件保留: %v", trace, target, err)
		writeJSONError(w, http.StatusInternalServerError, "备注保存失败，请检查运行目录写入权限")
		return
	}
	log.Printf("[账号备注] traceId=%s 结果=成功 账号=%q 字符数=%d 说明=仅更新本地备注文件，不改凭据、调度和统计",
		trace, target, utf8.RuneCountInString(remark))
	writeJSON(w, http.StatusOK, map[string]any{"target": target, "remark": remark, "saved": true})
}
