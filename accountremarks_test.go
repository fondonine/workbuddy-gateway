package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func TestAccountRemarkRoundTripAndStatusOverlay(t *testing.T) {
	isolatedGatewayConfig(t)
	accountMu.Lock()
	oldAccounts := accounts
	accounts = []*Account{{Path: "workbuddy-cn-a.json"}}
	accountMu.Unlock()
	t.Cleanup(func() {
		accountMu.Lock()
		accounts = oldAccounts
		accountMu.Unlock()
		accountRemarksCache.Lock()
		accountRemarksCache.values, accountRemarksCache.fingerprint = nil, ""
		accountRemarksCache.Unlock()
	})

	save := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		handleWebUIAccountRemark(rec, httptest.NewRequest(http.MethodPost, "/admin/api/account-remark", strings.NewReader(body)))
		return rec
	}
	if rec := save(`{"target":"workbuddy-cn-a.json","remark":"  主力号  "}`); rec.Code != http.StatusOK {
		t.Fatalf("save status=%d body=%s", rec.Code, rec.Body.String())
	}
	raw, err := os.ReadFile(accountRemarksFile)
	if err != nil {
		t.Fatal(err)
	}
	var stored map[string]string
	if err := json.Unmarshal(raw, &stored); err != nil || stored["workbuddy-cn-a.json"] != "主力号" {
		t.Fatalf("stored=%s err=%v", raw, err)
	}
	if rec := save(`{"target":"missing.json","remark":"x"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("unknown target must be rejected: %d", rec.Code)
	}
	if rec := save(`{"target":"workbuddy-cn-a.json","remark":"` + strings.Repeat("长", accountRemarkMaxRunes+1) + `"}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("overlong remark must be rejected: %d", rec.Code)
	}

	snapshot, _ := json.Marshal(statusSnapshot{UpdatedAt: time.Now().Unix(),
		Accounts: []accountSnapshot{{Path: "workbuddy-cn-a.json", State: "active"}}})
	if err := os.WriteFile(statusSnapshotFile, snapshot, 0600); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	handleWebUIStatus(rec, httptest.NewRequest(http.MethodGet, "/admin/api/status", nil))
	var body struct {
		Accounts []accountSnapshot `json:"accounts"`
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &body) != nil ||
		len(body.Accounts) != 1 || body.Accounts[0].Remark != "主力号" {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body.String())
	}

	if rec := save(`{"target":"workbuddy-cn-a.json","remark":""}`); rec.Code != http.StatusOK {
		t.Fatalf("clear status=%d body=%s", rec.Code, rec.Body.String())
	}
	if got := accountRemarkMap()["workbuddy-cn-a.json"]; got != "" {
		t.Fatalf("cleared remark still present: %q", got)
	}
}

func TestAccountRemarkReloadsEditedFile(t *testing.T) {
	chdirTemp(t)
	accountRemarksCache.Lock()
	accountRemarksCache.values, accountRemarksCache.fingerprint = nil, ""
	accountRemarksCache.Unlock()
	if err := os.WriteFile(accountRemarksFile, []byte(`{"a.json":"手工改"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if got := accountRemarkMap()["a.json"]; got != "手工改" {
		t.Fatalf("initial=%q", got)
	}
	// 确保 mtime 变化（Windows 文件时间精度足够，但显式设置更稳）。
	future := time.Now().Add(2 * time.Second)
	if err := os.Chtimes(accountRemarksFile, future, future); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(accountRemarksFile, []byte(`{"a.json":"改过了"}`), 0600); err != nil {
		t.Fatal(err)
	}
	if got := accountRemarkMap()["a.json"]; got != "改过了" {
		t.Fatalf("reloaded=%q", got)
	}
}
