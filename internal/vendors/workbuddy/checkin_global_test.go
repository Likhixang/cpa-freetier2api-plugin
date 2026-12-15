package workbuddy

import (
	"context"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"freetier2api-plugin/internal/core"
)

func TestGlobalCheckinUsesBillingStatusAndClaim(t *testing.T) {
	const statusPath = "/v2/billing/meter/checkin-activity-status"
	const claimPath = "/v2/billing/meter/daily-checkin"
	const balancePath = "/billing/meter/get-user-resource-summary"
	type reply struct {
		path   string
		status int
		body   string
	}
	active := reply{statusPath, http.StatusOK, `{"code":0,"data":{"active":true,"today_checked_in":false}}`}
	unauthorized := reply{claimPath, http.StatusUnauthorized, `{"code":401,"msg":"denied"}`}
	cases := []struct {
		name                 string
		replies              []reply
		already, notRecorded bool
		credit, streak       int64
		errText, message     string
	}{
		{name: "领取", replies: []reply{active, {claimPath, http.StatusOK, `{"code":0,"data":{"credit":25,"streak_days":3}}`}}, credit: 25, streak: 3},
		{name: "未开放", replies: []reply{{statusPath, http.StatusOK, `{"code":0,"data":{"active":false}}`}}, notRecorded: true},
		{name: "已签到蛇形字段", replies: []reply{{statusPath, http.StatusOK, `{"code":0,"data":{"active":true,"today_checked_in":true,"today_credit":50,"streak_days":7}}`}}, already: true, credit: 50, streak: 7},
		{name: "已签到驼峰字段", replies: []reply{{statusPath, http.StatusOK, `{"code":0,"data":{"active":true,"todayCheckedIn":true,"daily_credit":50}}`}}, already: true, credit: 50},
		{name: "预查失败不写入", replies: []reply{{statusPath, http.StatusServiceUnavailable, `{"code":10000,"msg":"busy"}`}}, errText: "busy"},
		{name: "只接受v2", replies: []reply{active, {claimPath, http.StatusNotFound, `{"code":404,"msg":"not found"}`}}, errText: "not found"},
		{name: "重复领取", replies: []reply{active, {claimPath, http.StatusBadRequest, `{"code":1001,"msg":"already"}`}}, already: true},
		{name: "无资格", replies: []reply{active, {claimPath, http.StatusBadRequest, `{"code":1002,"msg":"not eligible"}`}}, notRecorded: true, message: "not eligible"},
		{name: "活动结束", replies: []reply{active, {claimPath, http.StatusBadRequest, `{"code":1003,"msg":"ended"}`}}, notRecorded: true, message: "ended"},
		{name: "余额可读但领取被拒", replies: []reply{active, unauthorized, {balancePath, http.StatusOK, `{"code":0,"data":{"packages":[]}}`}}, notRecorded: true, message: "官方桌面端"},
		{name: "凭证失效", replies: []reply{active, unauthorized, {balancePath, http.StatusUnauthorized, `{"code":401,"msg":"expired"}`}}, errText: "denied"},
		{name: "回执未确认发放", replies: []reply{active, {claimPath, http.StatusOK, `{"code":0,"data":{}}`}}, notRecorded: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var calls, want []string
			for _, reply := range tc.replies {
				want = append(want, "POST https://www.workbuddy.ai"+reply.path)
			}
			installHostHTTP(t, func(method, url string) (int, string) {
				calls = append(calls, method+" "+url)
				i := len(calls) - 1
				if i >= len(want) || calls[i] != want[i] {
					return http.StatusInternalServerError, `{"code":500,"msg":"unexpected request"}`
				}
				return tc.replies[i].status, tc.replies[i].body
			})
			v := newInstance(core.Env{}, RegionGlobal).(*adapter)
			got, err := v.Checkin(context.Background(), &core.Credential{Native: testGlobalCredential("uid-checkin")})
			if !reflect.DeepEqual(calls, want) {
				t.Fatalf("calls = %v, want %v", calls, want)
			}
			if tc.errText != "" {
				if err == nil || !strings.Contains(err.Error(), tc.errText) || got != nil {
					t.Fatalf("result = %+v, error = %v; want %q", got, err, tc.errText)
				}
				return
			}
			if err != nil || got == nil || got.Already != tc.already || got.NotRecorded != tc.notRecorded || got.Credit != tc.credit || got.Streak != tc.streak || !strings.Contains(got.Message, tc.message) {
				t.Fatalf("result = %+v, error = %v; want already=%t notRecorded=%t credit=%d streak=%d message=%q", got, err, tc.already, tc.notRecorded, tc.credit, tc.streak, tc.message)
			}
		})
	}
}
