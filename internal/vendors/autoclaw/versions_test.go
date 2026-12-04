package autoclaw

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"freetier2api-plugin/internal/core"
	"freetier2api-plugin/internal/hostbridge"
	"freetier2api-plugin/internal/hostbridge/hostbridgetest"
)

// 期望值使用字面量，不复用实现常量，避免实现和测试一起漂移。
func assertClientVersion(t *testing.T, headers http.Header, want string) {
	t.Helper()
	if got := headers.Get("X-Version"); got != want {
		t.Errorf("X-Version = %q, want %q", got, want)
	}
	if got := headers.Get("User-Agent"); got != "AutoClaw/"+want {
		t.Errorf("User-Agent = %q, want %q", got, "AutoClaw/"+want)
	}
}

func TestClientVersionHeadersByRegion(t *testing.T) {
	for _, tc := range []struct {
		name   string
		region Region
		want   string
	}{
		{"cn", RegionCN, "2.7.0"},
		{"global", RegionGlobal, "2.6.1"},
		{"default", "", "2.7.0"},
		{"unknown", "unknown", "2.7.0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for name, apply := range map[string]func(*http.Request, string, Region){
				"userapi": ApplyUserAPIHeaders,
				"oauth":   ApplyOAuthHeaders,
				"models":  ApplyModelsHeaders,
				"chat": func(req *http.Request, token string, region Region) {
					ApplyChatHeaders(req, token, "model", region)
				},
			} {
				t.Run(name, func(t *testing.T) {
					req := httptest.NewRequest(http.MethodPost, "https://example.test", nil)
					apply(req, "token", tc.region)
					assertClientVersion(t, req.Header, tc.want)
					if got := req.Header.Get("Authorization"); got != "Bearer token" {
						t.Errorf("Authorization = %q", got)
					}
				})
			}
		})
	}
}

type versionStreamSink struct{}

func (versionStreamSink) Emit([]byte) error  { return nil }
func (versionStreamSink) Close(string) error { return nil }

// 两个实例共用测试地址，验证版本来自地区配置而不是上游域名。
// 自定义代理与 loopback 都应保持正确的地区身份。
func TestClientVersionOnConfiguredRegionRequests(t *testing.T) {
	hostbridgetest.UseLoopbackHost(t)
	for _, tc := range []struct {
		region Region
		want   string
	}{
		{RegionCN, "2.7.0"},
		{RegionGlobal, "2.6.1"},
	} {
		t.Run(string(tc.region), func(t *testing.T) {
			var paths []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assertClientVersion(t, r.Header, tc.want)
				paths = append(paths, r.URL.Path)
				switch r.URL.Path {
				case ChatPath:
					_, _ = w.Write([]byte(`{"choices":[]}`))
				case RefreshPath:
					_, _ = w.Write([]byte(`{"code":0,"data":{"access_token":"new-token"}}`))
				case ModelsConfigPath:
					_, _ = w.Write([]byte(`{"models":[{"id":"model"}]}`))
				case "/agent-assetmgr/api/v2/wallets":
					_, _ = w.Write([]byte(`{"code":0,"data":{"total_balance":1}}`))
				case CheckinPath:
					_, _ = w.Write([]byte(`{"code":0,"data":{"already_completed":true}}`))
				case UserInfoPath:
					_, _ = w.Write([]byte(`{"code":0}`))
				default:
					t.Errorf("unexpected path %q", r.URL.Path)
				}
			}))
			defer server.Close()

			v := newInstance(core.Env{}, tc.region).(*adapter)
			v.Configure(core.Settings{}, map[string]string{v.ID() + "_base_url": server.URL})
			native := &Credential{Region: tc.region, AccessToken: "token", RefreshToken: "refresh", DeviceID: "device"}
			cred := &core.Credential{Native: native}
			ctx := context.Background()
			req := &core.ExecuteRequest{Model: "model", Payload: []byte(`{"messages":[]}`)}
			if _, err := v.Execute(ctx, cred, req); err != nil {
				t.Fatal(err)
			}

			if _, err := v.Quota(ctx, cred); err != nil {
				t.Fatal(err)
			}
			if _, err := RefreshToken(ctx, v.resolveBaseURL(), native); err != nil {
				t.Fatal(err)
			}
			if _, err := v.Checkin(ctx, cred); err != nil {
				t.Fatal(err)
			}
			if err := reportLoginActive(ctx, v.resolveBaseURL(), native); err != nil {
				t.Fatal(err)
			}
			if _, err := FetchModels(ctx, v.resolveBaseURL(), "token", tc.region); err != nil {
				t.Fatal(err)
			}
			wantPaths := []string{ChatPath, "/agent-assetmgr/api/v2/wallets", RefreshPath, CheckinPath, UserInfoPath}
			if tc.region.IsGlobal() {
				wantPaths = append(wantPaths, ModelsConfigPath)
			}
			if len(paths) != len(wantPaths) {
				t.Fatalf("requested paths = %v, want %v", paths, wantPaths)
			}
			for i, want := range wantPaths {
				if paths[i] != want {
					t.Errorf("path[%d] = %q, want %q", i, paths[i], want)
				}
			}
		})
	}
}

func TestClientVersionOnConfiguredStreamRequests(t *testing.T) {
	for _, tc := range []struct {
		region Region
		want   string
	}{
		{RegionCN, "2.7.0"},
		{RegionGlobal, "2.6.1"},
	} {
		t.Run(string(tc.region), func(t *testing.T) {
			called := false
			hostbridge.Configure(func(_, method string, payload any) (json.RawMessage, error) {
				if method == "host.http.do_stream" {
					called = true
					raw, err := json.Marshal(payload)
					if err != nil {
						return nil, err
					}
					var req struct {
						URL     string      `json:"url"`
						Headers http.Header `json:"headers"`
					}
					if err := json.Unmarshal(raw, &req); err != nil {
						return nil, err
					}
					if req.URL != "https://example.test"+ChatPath {
						t.Errorf("stream URL = %q", req.URL)
					}
					assertClientVersion(t, req.Headers, tc.want)
					return json.RawMessage(`{"status_code":200,"stream_id":"test-stream"}`), nil
				}
				return json.RawMessage(`{"done":true}`), nil
			})
			t.Cleanup(func() { hostbridge.Configure(nil) })
			v := newInstance(core.Env{}, tc.region).(*adapter)
			v.Configure(core.Settings{}, map[string]string{v.ID() + "_base_url": "https://example.test"})
			cred := &core.Credential{Native: &Credential{Region: tc.region, AccessToken: "token"}}
			if err := v.ExecuteStream(context.Background(), cred, &core.ExecuteRequest{Model: "model", Payload: []byte(`{}`)}, versionStreamSink{}); err != nil {
				t.Fatal(err)
			}
			if !called {
				t.Fatal("stream request was not sent")
			}
		})
	}
}

func TestClientVersionOnLoginRequests(t *testing.T) {
	hostbridgetest.UseLoopbackHost(t)
	ctx := context.Background()
	var paths []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		paths = append(paths, r.URL.Path)
		want := "2.6.1"
		if r.URL.Path == SendCodePath || r.URL.Path == LoginPath {
			want = "2.7.0"
		}
		assertClientVersion(t, r.Header, want)
		switch r.URL.Path {
		case SendCodePath:
			_, _ = w.Write([]byte(`{"code":0,"data":{"result":true}}`))
		case OAuthCaptchaConfigPath:
			_, _ = w.Write([]byte(`{"code":0,"data":{"enabled":true}}`))
		case OAuthURLPathGoogle, OAuthURLPathZai:
			_, _ = w.Write([]byte(`{"code":0,"data":{"oauth_url":"https://example.test/login"}}`))
		case LoginPath, OAuthLoginPathGoogle, OAuthLoginPathZai:
			_, _ = w.Write([]byte(`{"code":0,"data":{"access_token":"token","user_id":"user"}}`))
		default:
			t.Errorf("unexpected path %q", r.URL.Path)
		}
	}))
	defer server.Close()

	session, err := SendLoginCode(ctx, server.URL, "13812345678")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := VerifyLoginCode(ctx, server.URL, session, "13812345678", "123456"); err != nil {
		t.Fatal(err)
	}
	if _, err := OAuthCaptchaConfig(ctx, server.URL); err != nil {
		t.Fatal(err)
	}
	for _, vendor := range []oauthVendor{oauthVendorGoogle, oauthVendorZai} {
		navigateURI := OAuthNavigateURI(vendor, 0)
		if _, err := OAuthRequestURL(ctx, server.URL, vendor, navigateURI, "captcha", "device"); err != nil {
			t.Fatal(err)
		}
		if _, err := OAuthExchangeCode(ctx, server.URL, vendor, "code", "state", navigateURI, "device"); err != nil {
			t.Fatal(err)
		}
	}
	wantPaths := []string{SendCodePath, LoginPath, OAuthCaptchaConfigPath, OAuthURLPathGoogle, OAuthLoginPathGoogle, OAuthURLPathZai, OAuthLoginPathZai}
	if len(paths) != len(wantPaths) {
		t.Fatalf("requested paths = %v, want %v", paths, wantPaths)
	}
	for i, want := range wantPaths {
		if paths[i] != want {
			t.Errorf("path[%d] = %q, want %q", i, paths[i], want)
		}
	}
}
