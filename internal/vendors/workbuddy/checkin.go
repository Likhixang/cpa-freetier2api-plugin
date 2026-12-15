package workbuddy

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"freetier2api-plugin/internal/core"
)

// globalDailyCheckin follows the WorkBuddy AI desktop billing flow supported by Magpie 0.2.71.
// A missing or failed status response must never cause a claim.
func (c *Client) globalDailyCheckin(cred *Credential, base string) (*CheckinResult, error) {
	if reason := checkinUnsupportedReason(cred); reason != "" {
		return &CheckinResult{NotRecorded: true, Message: reason}, nil
	}
	status, code, msg, data, raw, err := c.claimDailyCheckin(cred, base+checkinActivityStatusPath)
	if err != nil {
		return nil, fmt.Errorf("查询签到状态: %w", err)
	}
	if result := globalCheckinOutcome(status, code, msg); result != nil {
		return result, nil
	}
	if code != 0 || status >= http.StatusBadRequest {
		return nil, fmt.Errorf("查询签到状态: %w", globalCheckinError(status, code, raw))
	}
	var activity struct {
		Active       *bool  `json:"active"`
		Checked      *bool  `json:"today_checked_in"`
		CheckedCamel bool   `json:"todayCheckedIn"`
		TodayCredit  *int64 `json:"today_credit"`
		DailyCredit  int64  `json:"daily_credit"`
		Streak       int64  `json:"streak_days"`
	}
	if err := json.Unmarshal(data, &activity); err != nil {
		return nil, fmt.Errorf("解析签到状态: %w", err)
	}
	if activity.Active == nil {
		return nil, fmt.Errorf("签到状态缺少 active 字段")
	}
	if !*activity.Active {
		return &CheckinResult{NotRecorded: true, Message: "签到活动未开启"}, nil
	}
	checked := activity.CheckedCamel
	if activity.Checked != nil {
		checked = *activity.Checked
	}
	if checked {
		credit := activity.DailyCredit
		if activity.TodayCredit != nil {
			credit = *activity.TodayCredit
		}
		return &CheckinResult{Already: true, Credit: credit, Streak: activity.Streak}, nil
	}

	status, code, msg, data, raw, err = c.claimDailyCheckin(cred, base+dailyCheckinPathV2)
	if status == http.StatusUnauthorized {
		probeStatus, probeCode, _, probeData, _, probeErr := c.claimDailyCheckin(cred, base+"/billing/meter/get-user-resource-summary")
		if probeErr == nil && probeStatus == http.StatusOK && probeCode == 0 && len(probeData) > 0 && string(probeData) != "null" {
			return &CheckinResult{NotRecorded: true, Message: "签到请求被拒绝，请使用 WorkBuddy AI 官方桌面端签到"}, nil
		}
	}
	if err != nil {
		return nil, err
	}
	if result := globalCheckinOutcome(status, code, msg); result != nil {
		return result, nil
	}
	if code != 0 || status >= http.StatusBadRequest {
		return nil, globalCheckinError(status, code, raw)
	}
	var receipt struct {
		Credit  int64  `json:"credit"`
		Streak  int64  `json:"streak_days"`
		Message string `json:"message"`
	}
	if len(data) != 0 {
		if err := json.Unmarshal(data, &receipt); err != nil {
			return nil, fmt.Errorf("解析签到回执: %w", err)
		}
	}
	if receipt.Credit <= 0 {
		return &CheckinResult{NotRecorded: true, Message: core.FirstNonEmpty(receipt.Message, msg, "签到回执未确认积分发放")}, nil
	}
	return &CheckinResult{Credit: receipt.Credit, Streak: receipt.Streak, Message: core.FirstNonEmpty(receipt.Message, msg)}, nil
}

func globalCheckinOutcome(status int, code int64, msg string) *CheckinResult {
	if status == http.StatusUnauthorized || status >= http.StatusInternalServerError {
		return nil
	}
	switch code {
	case 1001:
		return &CheckinResult{Already: true}
	case 1002:
		return &CheckinResult{NotRecorded: true, Message: core.FirstNonEmpty(msg, "账号没有签到资格")}
	case 1003:
		return &CheckinResult{NotRecorded: true, Message: core.FirstNonEmpty(msg, "签到活动未开启或已结束")}
	}
	return nil
}

func globalCheckinError(status int, code int64, raw []byte) error {
	if code == 10000 && status < http.StatusBadRequest {
		return &core.Failure{Kind: core.FailureKindTransient, Status: status, Code: "10000", Msg: Classify(status, string(raw)).Msg}
	}
	return Classify(status, string(raw))
}

// The international meter uses the account login and plain billing headers. Do not send
// the CLI user-agent or synthesize a desktop device token when the server requires its app.
func (c *Client) applyGlobalCheckinHeaders(req *http.Request, cred *Credential) {
	version := core.FirstNonEmpty(c.opts.ClientVersion, defaultClientVersion)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "WorkBuddy/"+version)
	req.Header.Set("Authorization", "Bearer "+cred.AccessTokenValue())
	req.Header.Set("X-User-Id", cred.UIDValue())
	req.Header.Set("X-Domain", core.FirstNonEmpty(strings.TrimSpace(cred.DomainValue()), req.URL.Hostname()))
	req.Header.Set("X-Product", "SaaS")
	req.Header.Set("X-IDE-Type", "WorkBuddy")
}
