package controlled

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/xielforever/MCPGuard/internal/metadata"
)

func TestNotificationSSRFValidation(t *testing.T) {
	blocked := []string{
		"",
		"http://open.feishu.cn/open-apis/bot/v2/hook/abc",
		"https://localhost/hook",
		"https://sub.localhost/hook",
		"https://service.local/hook",
		"https://metadata.internal/hook",
		"https://127.0.0.1/hook",
		"https://10.0.0.1/hook",
		"https://172.16.0.5/hook",
		"https://192.168.1.10/hook",
		"https://169.254.169.254/latest/meta-data/",
		"https://100.64.0.1/hook",
		"https://[::1]/hook",
		"https://user:pass@open.feishu.cn/hook",
		"https://open.feishu.cn/hook#frag",
		"ftp://open.feishu.cn/hook",
	}
	for _, raw := range blocked {
		if err := validateNotificationURL(raw, false); err == nil {
			t.Fatalf("expected URL %q to be rejected", raw)
		}
	}

	allowed := []string{
		"https://open.feishu.cn/open-apis/bot/v2/hook/123456",
		"https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=abc",
		"https://oapi.dingtalk.com/robot/send?access_token=xyz",
		"https://hooks.example.com/mcpguard",
	}
	for _, raw := range allowed {
		if err := validateNotificationURL(raw, false); err != nil {
			t.Fatalf("expected URL %q to be allowed, got: %v", raw, err)
		}
	}

	if err := validateNotificationURL("http://127.0.0.1:18080/hook", true); err != nil {
		t.Fatalf("expected loopback http allowed in test mode, got: %v", err)
	}
	if err := validateNotificationURL("http://10.0.0.1:18080/hook", true); err == nil {
		t.Fatalf("expected non-loopback private http to remain blocked even in test mode")
	}

	for _, ip := range []string{"127.0.0.1", "10.1.2.3", "169.254.169.254", "100.64.1.1", "::1", "fe80::1", "fc00::1"} {
		if isPublicRoutableIP(netip.MustParseAddr(ip)) {
			t.Fatalf("expected %s to be non-public", ip)
		}
	}
	for _, ip := range []string{"8.8.8.8", "1.1.1.1", "2606:4700:4700::1111"} {
		if !isPublicRoutableIP(netip.MustParseAddr(ip)) {
			t.Fatalf("expected %s to be public", ip)
		}
	}
}

func TestMaskChannelTargetHidesSecrets(t *testing.T) {
	hint := maskChannelTarget(ChannelWeCom, channelSecretConfig{
		WebhookURL: "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=super-secret-key-999",
	})
	if strings.Contains(hint, "super-secret-key") {
		t.Fatalf("wecom hint leaked secret query param: %q", hint)
	}
	tgHint := maskChannelTarget(ChannelTelegram, channelSecretConfig{
		BotToken: "123456:SECRET_BOT_TOKEN",
		ChatID:   "-1001234567890",
	})
	if strings.Contains(tgHint, "SECRET_BOT_TOKEN") || strings.Contains(tgHint, "123456789") {
		t.Fatalf("telegram hint leaked token or full chat id: %q", tgHint)
	}
}

func TestChannelConfigValidation(t *testing.T) {
	if err := validateChannelConfig("slack", channelSecretConfig{WebhookURL: "https://hooks.example.com"}, false); err == nil {
		t.Fatal("expected unknown kind rejected")
	}
	if err := validateChannelConfig(ChannelWeCom, channelSecretConfig{WebhookURL: "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=k", Secret: "not-allowed"}, false); err == nil {
		t.Fatal("expected secret on wecom rejected")
	}
	if err := validateChannelConfig(ChannelTelegram, channelSecretConfig{BotToken: "bad token/path", ChatID: "123"}, false); err == nil {
		t.Fatal("expected invalid telegram bot token rejected")
	}
	if err := validateChannelConfig(ChannelTelegram, channelSecretConfig{BotToken: "123:abc", ChatID: "-1001", APIOrigin: "http://127.0.0.1:9999"}, false); err == nil {
		t.Fatal("expected telegram apiOrigin rejected outside test mode")
	}
	if err := validateChannelConfig(ChannelFeishu, channelSecretConfig{WebhookURL: "https://open.feishu.cn/open-apis/bot/v2/hook/abc", Secret: "sec"}, false); err != nil {
		t.Fatalf("expected valid feishu config, got: %v", err)
	}
}

func TestChannelDeliverAllProviders(t *testing.T) {
	notice := ApprovalNotice{
		Event:      "APPROVAL_REQUIRED",
		ActionID:   "11111111-2222-3333-4444-555555555555",
		ToolName:   "k8s.rollout_restart",
		Resource:   "prod-cluster",
		Requester:  "alice",
		ExpiresAt:  time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC),
		ConsoleURL: "http://127.0.0.1:8080/web/#action=11111111-2222-3333-4444-555555555555",
	}
	fixedNow := time.Date(2026, 12, 8, 11, 55, 0, 0, time.UTC)
	client := newNotificationHTTPClient(true)

	t.Run("feishu signed interactive card", func(t *testing.T) {
		var got map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewDecoder(r.Body).Decode(&got)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"code":0,"msg":"success"}`))
		}))
		defer srv.Close()

		cfg := channelSecretConfig{WebhookURL: srv.URL + "/hook", Secret: "feishu-sec"}
		if err := deliverToChannel(context.Background(), client, ChannelFeishu, cfg, notice, fixedNow); err != nil {
			t.Fatalf("feishu delivery failed: %v", err)
		}
		if got["msg_type"] != "interactive" {
			t.Fatalf("expected interactive msg_type, got %v", got["msg_type"])
		}
		ts, _ := got["timestamp"].(string)
		if got["sign"] != signFeishu(ts, "feishu-sec") {
			t.Fatalf("feishu signature mismatch")
		}
	})

	t.Run("feishu rejects non-zero code", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write([]byte(`{"code":19021,"msg":"sign match fail"}`))
		}))
		defer srv.Close()
		cfg := channelSecretConfig{WebhookURL: srv.URL + "/hook"}
		if err := deliverToChannel(context.Background(), client, ChannelFeishu, cfg, notice, fixedNow); err == nil {
			t.Fatal("expected feishu error on non-zero code")
		}
	})

	t.Run("wecom markdown", func(t *testing.T) {
		var got map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_ = json.NewDecoder(r.Body).Decode(&got)
			_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
		}))
		defer srv.Close()

		cfg := channelSecretConfig{WebhookURL: srv.URL + "/wecom?key=abc"}
		if err := deliverToChannel(context.Background(), client, ChannelWeCom, cfg, notice, fixedNow); err != nil {
			t.Fatalf("wecom delivery failed: %v", err)
		}
		if got["msgtype"] != "markdown" {
			t.Fatalf("expected markdown msgtype, got %v", got["msgtype"])
		}
	})

	t.Run("dingtalk signed markdown", func(t *testing.T) {
		var gotQuery string
		var gotTS, gotSign string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotQuery = r.URL.RawQuery
			gotTS = r.URL.Query().Get("timestamp")
			gotSign = r.URL.Query().Get("sign")
			_, _ = w.Write([]byte(`{"errcode":0,"errmsg":"ok"}`))
		}))
		defer srv.Close()

		cfg := channelSecretConfig{WebhookURL: srv.URL + "/robot/send?access_token=tok", Secret: "SEC123456"}
		if err := deliverToChannel(context.Background(), client, ChannelDingTalk, cfg, notice, fixedNow); err != nil {
			t.Fatalf("dingtalk delivery failed: %v", err)
		}
		if gotTS == "" || gotSign != signDingTalk(gotTS, "SEC123456") {
			t.Fatalf("dingtalk signature mismatch (query=%q)", gotQuery)
		}
	})

	t.Run("telegram bot api", func(t *testing.T) {
		var gotPath string
		var got map[string]any
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPath = r.URL.Path
			_ = json.NewDecoder(r.Body).Decode(&got)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}))
		defer srv.Close()

		cfg := channelSecretConfig{BotToken: "999:tok", ChatID: "-10088", APIOrigin: srv.URL}
		if err := deliverToChannel(context.Background(), client, ChannelTelegram, cfg, notice, fixedNow); err != nil {
			t.Fatalf("telegram delivery failed: %v", err)
		}
		if gotPath != "/bot999:tok/sendMessage" || got["chat_id"] != "-10088" {
			t.Fatalf("unexpected telegram request path=%q chat_id=%v", gotPath, got["chat_id"])
		}
	})

	t.Run("generic webhook with HMAC signature", func(t *testing.T) {
		var gotBody []byte
		var gotTS, gotSig string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotTS = r.Header.Get("X-MCPGuard-Timestamp")
			gotSig = r.Header.Get("X-MCPGuard-Signature")
			gotBody, _ = io.ReadAll(r.Body)
			w.WriteHeader(http.StatusAccepted)
		}))
		defer srv.Close()

		cfg := channelSecretConfig{WebhookURL: srv.URL + "/events", Secret: "whsec_test"}
		if err := deliverToChannel(context.Background(), client, ChannelWebhook, cfg, notice, fixedNow); err != nil {
			t.Fatalf("webhook delivery failed: %v", err)
		}
		if gotTS == "" || gotSig != signWebhook(gotTS, gotBody, "whsec_test") {
			t.Fatalf("webhook HMAC signature mismatch")
		}
		var payload map[string]any
		if err := json.Unmarshal(gotBody, &payload); err != nil {
			t.Fatalf("invalid webhook json: %v", err)
		}
		if payload["event"] != "APPROVAL_REQUIRED" || payload["toolName"] != "k8s.rollout_restart" {
			t.Fatalf("unexpected webhook payload: %v", payload)
		}
	})
}

func TestChannelVaultRoundTrip(t *testing.T) {
	encKey, planKey := make([]byte, 32), make([]byte, 32)
	encKey[0], planKey[0] = 1, 2
	vault, err := metadata.NewVault(encKey, planKey)
	if err != nil {
		t.Fatalf("NewVault: %v", err)
	}
	orig := channelSecretConfig{WebhookURL: "https://open.feishu.cn/open-apis/bot/v2/hook/abc", Secret: "s3cr3t"}
	raw, _ := json.Marshal(orig)
	binding := channelVaultBinding("org-1", "chan-1")
	cipher := vault.Seal(raw, binding)
	plain, err := vault.Open(cipher, binding)
	if err != nil {
		t.Fatalf("Vault Open failed: %v", err)
	}
	var decoded channelSecretConfig
	if err := json.Unmarshal(plain, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if decoded != orig {
		t.Fatalf("decoded config mismatch: got %+v want %+v", decoded, orig)
	}
	if _, err := vault.Open(cipher, channelVaultBinding("org-2", "chan-1")); err == nil {
		t.Fatal("expected cross-org vault open to fail")
	}
}

func TestFanOutDeliverConcurrentAndPartialFailure(t *testing.T) {
	notice := ApprovalNotice{
		Event:      "APPROVAL_REQUIRED",
		ActionID:   "11111111-2222-3333-4444-555555555555",
		ToolName:   "k8s.rollout_restart",
		Resource:   "prod-cluster",
		Requester:  "alice",
		ExpiresAt:  time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC),
		ConsoleURL: "http://127.0.0.1:8080/web/#action=11111111-2222-3333-4444-555555555555",
	}
	client := newNotificationHTTPClient(true)

	slowOK := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(120 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	defer slowOK.Close()

	failSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	}))
	defer failSrv.Close()

	channels := []loadedChannel{
		{id: "1", name: "slow-1", kind: ChannelWebhook, cfg: channelSecretConfig{WebhookURL: slowOK.URL + "/1"}},
		{id: "2", name: "slow-2", kind: ChannelWebhook, cfg: channelSecretConfig{WebhookURL: slowOK.URL + "/2"}},
		{id: "3", name: "slow-3", kind: ChannelWebhook, cfg: channelSecretConfig{WebhookURL: slowOK.URL + "/3"}},
		{id: "4", name: "fail-1", kind: ChannelWebhook, cfg: channelSecretConfig{WebhookURL: failSrv.URL + "/4"}},
	}
	start := time.Now()
	ok, errSummary := fanOutDeliver(context.Background(), client, channels, notice, start)
	elapsed := time.Since(start)
	if !ok {
		t.Fatalf("expected partial success ok=true, got false (err=%q)", errSummary)
	}
	if !strings.Contains(errSummary, "webhook:") {
		t.Fatalf("expected failure summary to mention failed channel, got %q", errSummary)
	}
	if elapsed >= 300*time.Millisecond {
		t.Fatalf("expected concurrent fan-out (<300ms for three 120ms channels), took %v", elapsed)
	}

	allFail := []loadedChannel{
		{id: "f1", name: "fail-1", kind: ChannelWebhook, cfg: channelSecretConfig{WebhookURL: failSrv.URL + "/a"}},
	}
	if ok, _ := fanOutDeliver(context.Background(), client, allFail, notice, time.Now()); ok {
		t.Fatal("expected ok=false when all channels fail")
	}
}
