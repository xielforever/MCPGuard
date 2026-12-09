package controlled

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/xielforever/MCPGuard/internal/metadata"
)

const (
	ChannelFeishu   = "feishu"
	ChannelWeCom    = "wecom"
	ChannelDingTalk = "dingtalk"
	ChannelTelegram = "telegram"
	ChannelWebhook  = "webhook"
)

var validChannelKinds = map[string]bool{
	ChannelFeishu:   true,
	ChannelWeCom:    true,
	ChannelDingTalk: true,
	ChannelTelegram: true,
	ChannelWebhook:  true,
}

type channelSecretConfig struct {
	WebhookURL string `json:"webhookUrl,omitempty"`
	Secret     string `json:"secret,omitempty"`
	BotToken   string `json:"botToken,omitempty"`
	ChatID     string `json:"chatId,omitempty"`
	APIOrigin  string `json:"apiOrigin,omitempty"`
}

// NotificationChannelSummary is the non-secret view returned to Console admins.
type NotificationChannelSummary struct {
	ID             string     `json:"id"`
	Name           string     `json:"name"`
	Kind           string     `json:"kind"`
	Enabled        bool       `json:"enabled"`
	HasSecret      bool       `json:"hasSecret"`
	TargetHint     string     `json:"targetHint"`
	LastTestStatus string     `json:"lastTestStatus"`
	LastTestError  string     `json:"lastTestError"`
	LastTestedAt   *time.Time `json:"lastTestedAt,omitempty"`
	CreatedAt      time.Time  `json:"createdAt"`
	UpdatedAt      time.Time  `json:"updatedAt"`
}

// ApprovalNotice carries only safe metadata for outbound approval notifications.
// It never carries business arguments, SQL text, credentials, or approval codes.
type ApprovalNotice struct {
	Event      string
	ActionID   string
	ToolName   string
	Resource   string
	Requester  string
	ExpiresAt  time.Time
	ConsoleURL string
}

var cgnatPrefix = netip.MustParsePrefix("100.64.0.0/10")

func isPublicRoutableIP(addr netip.Addr) bool {
	addr = addr.Unmap()
	if !addr.IsValid() || addr.Zone() != "" {
		return false
	}
	if addr.IsUnspecified() || addr.IsLoopback() || addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() ||
		addr.IsMulticast() || addr.IsInterfaceLocalMulticast() {
		return false
	}
	if addr.Is4() && cgnatPrefix.Contains(addr) {
		return false
	}
	return true
}

func validateNotificationURL(raw string, allowLoopback bool) error {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > 2048 || strings.ContainsAny(raw, " \r\n\t") {
		return errors.New("invalid notification URL")
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.Fragment != "" {
		return errors.New("invalid notification URL")
	}
	host := strings.ToLower(u.Hostname())
	if host == "" {
		return errors.New("invalid notification URL host")
	}
	if allowLoopback {
		if u.Scheme != "https" && u.Scheme != "http" {
			return errors.New("notification URL must use https")
		}
		if u.Scheme == "http" {
			if host != "localhost" {
				ip, err := netip.ParseAddr(host)
				if err != nil || !ip.IsLoopback() {
					return errors.New("http notification URL is only allowed for loopback in tests")
				}
			}
			return nil
		}
	} else {
		if u.Scheme != "https" {
			return errors.New("notification URL must use https")
		}
		if host == "localhost" || strings.HasSuffix(host, ".localhost") || strings.HasSuffix(host, ".local") || strings.HasSuffix(host, ".internal") {
			return errors.New("notification URL host is not allowed")
		}
		if ip, err := netip.ParseAddr(host); err == nil {
			if !isPublicRoutableIP(ip) {
				return errors.New("notification URL IP is not allowed")
			}
		}
	}
	return nil
}

func newNotificationHTTPClient(allowLoopback bool) *http.Client {
	dialer := &net.Dialer{Timeout: 2 * time.Second}
	resolver := net.DefaultResolver
	return &http.Client{
		Timeout: 4 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
		Transport: &http.Transport{
			Proxy:                  nil,
			DisableKeepAlives:      true,
			MaxResponseHeaderBytes: 8192,
			ResponseHeaderTimeout:  3 * time.Second,
			DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
				host, port, err := net.SplitHostPort(address)
				if err != nil {
					return nil, errors.New("invalid notification dial address")
				}
				var candidates []netip.Addr
				if ip, err := netip.ParseAddr(host); err == nil {
					candidates = []netip.Addr{ip.Unmap()}
				} else {
					ips, err := resolver.LookupNetIP(ctx, "ip", host)
					if err != nil || len(ips) == 0 {
						return nil, errors.New("notification destination could not be resolved")
					}
					for _, ip := range ips {
						candidates = append(candidates, ip.Unmap())
					}
				}
				allowed := make([]netip.Addr, 0, len(candidates))
				for _, ip := range candidates {
					if isPublicRoutableIP(ip) || (allowLoopback && ip.IsLoopback()) {
						allowed = append(allowed, ip)
					}
				}
				if len(allowed) == 0 {
					return nil, errors.New("notification destination blocked by egress policy")
				}
				var lastErr error
				for _, ip := range allowed {
					conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
					if err == nil {
						return conn, nil
					}
					lastErr = err
					if ctx.Err() != nil {
						break
					}
				}
				if lastErr == nil {
					lastErr = errors.New("notification destination unreachable")
				}
				return nil, lastErr
			},
		},
	}
}

func validateChannelConfig(kind string, cfg channelSecretConfig, allowLoopback bool) error {
	if !validChannelKinds[kind] {
		return ErrInput
	}
	switch kind {
	case ChannelFeishu, ChannelWeCom, ChannelDingTalk, ChannelWebhook:
		if err := validateNotificationURL(cfg.WebhookURL, allowLoopback); err != nil {
			return ErrInput
		}
		if len(cfg.Secret) > 512 {
			return ErrInput
		}
		if kind == ChannelWeCom && cfg.Secret != "" {
			return ErrInput
		}
	case ChannelTelegram:
		if cfg.BotToken == "" || len(cfg.BotToken) > 256 || strings.ContainsAny(cfg.BotToken, "/ ?#\r\n\t") {
			return ErrInput
		}
		if cfg.ChatID == "" || len(cfg.ChatID) > 128 || strings.ContainsAny(cfg.ChatID, " \r\n\t") {
			return ErrInput
		}
		if cfg.APIOrigin != "" {
			if !allowLoopback {
				return ErrInput
			}
			if err := validateNotificationURL(cfg.APIOrigin, true); err != nil {
				return ErrInput
			}
		}
	}
	return nil
}

func maskChannelTarget(kind string, cfg channelSecretConfig) string {
	if kind == ChannelTelegram {
		id := cfg.ChatID
		if len(id) <= 4 {
			return "Chat ***"
		}
		return "Chat " + id[:2] + "***" + id[len(id)-2:]
	}
	u, err := url.Parse(cfg.WebhookURL)
	if err != nil || u.Host == "" {
		return "已配置"
	}
	path := u.Path
	if len(path) > 24 {
		path = path[:18] + "/***"
	} else if path != "" && path != "/" {
		parts := strings.Split(strings.TrimPrefix(path, "/"), "/")
		if len(parts) > 0 {
			last := parts[len(parts)-1]
			if len(last) > 8 {
				parts[len(parts)-1] = last[:4] + "***"
			}
		}
		path = "/" + strings.Join(parts, "/")
	}
	return u.Scheme + "://" + u.Host + path
}

func channelVaultBinding(orgID, channelID string) string {
	return orgID + "/notification_channel/" + channelID + "/local-v1"
}

func signFeishu(timestamp, secret string) string {
	key := timestamp + "\n" + secret
	mac := hmac.New(sha256.New, []byte(key))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

func signDingTalk(timestampMs, secret string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(timestampMs + "\n" + secret))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

func signWebhook(timestamp string, body []byte, secret string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(timestamp))
	mac.Write([]byte("."))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func formatNoticeLines(notice ApprovalNotice) (title, markdown, plain string) {
	if notice.Event == "TEST" {
		title = "执契 · 审批通知渠道连通性测试"
		plain = title + "\n该消息用于验证高危操作审批通知渠道已正确接入。"
		if notice.ConsoleURL != "" {
			plain += "\n控制台入口：" + notice.ConsoleURL
		}
		markdown = "**" + title + "**\n> 该消息用于验证高危操作审批通知渠道已正确接入。"
		if notice.ConsoleURL != "" {
			markdown += "\n控制台入口：" + notice.ConsoleURL
		}
		return title, markdown, plain
	}
	title = "执契 · 高危操作待审批"
	var mdLines []string
	var txtLines []string
	mdLines = append(mdLines, "**"+title+"**")
	txtLines = append(txtLines, "执契有一笔高危操作待审批。")
	if notice.ToolName != "" {
		mdLines = append(mdLines, "- 操作工具：`"+notice.ToolName+"`")
		txtLines = append(txtLines, "操作工具："+notice.ToolName)
	}
	if notice.Resource != "" {
		mdLines = append(mdLines, "- 目标资源：`"+notice.Resource+"`")
		txtLines = append(txtLines, "目标资源："+notice.Resource)
	}
	if notice.Requester != "" {
		mdLines = append(mdLines, "- 申请人："+notice.Requester)
		txtLines = append(txtLines, "申请人："+notice.Requester)
	}
	if notice.ActionID != "" {
		mdLines = append(mdLines, "- 操作编号：`"+notice.ActionID+"`")
		txtLines = append(txtLines, "操作编号："+notice.ActionID)
	}
	if !notice.ExpiresAt.IsZero() {
		exp := notice.ExpiresAt.UTC().Format(time.RFC3339)
		mdLines = append(mdLines, "- 到期时间："+exp)
		txtLines = append(txtLines, "到期时间："+exp)
	}
	if notice.ConsoleURL != "" {
		mdLines = append(mdLines, "- 审批入口："+notice.ConsoleURL)
		txtLines = append(txtLines, "请打开控制台审批："+notice.ConsoleURL)
	}
	return title, strings.Join(mdLines, "\n"), strings.Join(txtLines, "\n")
}

func buildChannelRequest(ctx context.Context, kind string, cfg channelSecretConfig, notice ApprovalNotice, now time.Time) (*http.Request, error) {
	title, mdText, plainText := formatNoticeLines(notice)
	switch kind {
	case ChannelFeishu:
		elements := []any{
			map[string]any{
				"tag":     "markdown",
				"content": mdText,
			},
		}
		if notice.ConsoleURL != "" {
			elements = append(elements, map[string]any{
				"tag": "action",
				"actions": []any{
					map[string]any{
						"tag":  "button",
						"type": "primary",
						"text": map[string]any{"tag": "plain_text", "content": "打开控制台审批"},
						"url":  notice.ConsoleURL,
					},
				},
			})
		}
		payload := map[string]any{
			"msg_type": "interactive",
			"card": map[string]any{
				"header": map[string]any{
					"template": "orange",
					"title":    map[string]any{"tag": "plain_text", "content": title},
				},
				"elements": elements,
			},
		}
		if cfg.Secret != "" {
			ts := strconv.FormatInt(now.Unix(), 10)
			payload["timestamp"] = ts
			payload["sign"] = signFeishu(ts, cfg.Secret)
		}
		body, _ := json.Marshal(payload)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.WebhookURL, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		return req, nil

	case ChannelWeCom:
		payload := map[string]any{
			"msgtype": "markdown",
			"markdown": map[string]any{
				"content": mdText,
			},
		}
		body, _ := json.Marshal(payload)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.WebhookURL, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		return req, nil

	case ChannelDingTalk:
		targetURL := cfg.WebhookURL
		if cfg.Secret != "" {
			u, err := url.Parse(targetURL)
			if err != nil {
				return nil, err
			}
			tsMs := strconv.FormatInt(now.UnixMilli(), 10)
			q := u.Query()
			q.Set("timestamp", tsMs)
			q.Set("sign", signDingTalk(tsMs, cfg.Secret))
			u.RawQuery = q.Encode()
			targetURL = u.String()
		}
		payload := map[string]any{
			"msgtype": "markdown",
			"markdown": map[string]any{
				"title": title,
				"text":  mdText,
			},
		}
		body, _ := json.Marshal(payload)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		return req, nil

	case ChannelTelegram:
		origin := "https://api.telegram.org"
		if cfg.APIOrigin != "" {
			origin = strings.TrimRight(cfg.APIOrigin, "/")
		}
		payload := map[string]any{
			"chat_id":              cfg.ChatID,
			"text":                 plainText,
			"link_preview_options": map[string]bool{"is_disabled": true},
		}
		body, _ := json.Marshal(payload)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, origin+"/bot"+cfg.BotToken+"/sendMessage", bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		return req, nil

	case ChannelWebhook:
		eventName := notice.Event
		if eventName == "" {
			eventName = "APPROVAL_REQUIRED"
		}
		payload := map[string]any{
			"event":      eventName,
			"actionId":   notice.ActionID,
			"toolName":   notice.ToolName,
			"resource":   notice.Resource,
			"requester":  notice.Requester,
			"consoleUrl": notice.ConsoleURL,
			"sentAt":     now.UTC().Format(time.RFC3339),
		}
		if !notice.ExpiresAt.IsZero() {
			payload["expiresAt"] = notice.ExpiresAt.UTC().Format(time.RFC3339)
		}
		body, _ := json.Marshal(payload)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.WebhookURL, bytes.NewReader(body))
		if err != nil {
			return nil, err
		}
		req.Header.Set("Content-Type", "application/json")
		if cfg.Secret != "" {
			ts := strconv.FormatInt(now.Unix(), 10)
			req.Header.Set("X-MCPGuard-Timestamp", ts)
			req.Header.Set("X-MCPGuard-Signature", signWebhook(ts, body, cfg.Secret))
		}
		return req, nil
	default:
		return nil, ErrInput
	}
}

func deliverToChannel(ctx context.Context, client *http.Client, kind string, cfg channelSecretConfig, notice ApprovalNotice, now time.Time) error {
	req, err := buildChannelRequest(ctx, kind, cfg, notice, now)
	if err != nil {
		return errors.New("notification request rejected")
	}
	resp, err := client.Do(req)
	if err != nil {
		return errors.New("notification unavailable")
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8193))
	if err != nil || len(raw) > 8192 {
		return errors.New("notification response invalid")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("notification rejected (HTTP %d)", resp.StatusCode)
	}
	switch kind {
	case ChannelFeishu:
		var ack struct {
			Code       *int `json:"code"`
			StatusCode *int `json:"StatusCode"`
		}
		if err := json.Unmarshal(raw, &ack); err != nil {
			return errors.New("feishu response invalid")
		}
		if (ack.Code != nil && *ack.Code != 0) || (ack.StatusCode != nil && *ack.StatusCode != 0) {
			return errors.New("feishu rejected message")
		}
	case ChannelWeCom, ChannelDingTalk:
		var ack struct {
			ErrCode int `json:"errcode"`
		}
		if err := json.Unmarshal(raw, &ack); err != nil || ack.ErrCode != 0 {
			return errors.New(kind + " rejected message")
		}
	case ChannelTelegram:
		var ack struct {
			OK bool `json:"ok"`
		}
		if err := json.Unmarshal(raw, &ack); err != nil || !ack.OK {
			return errors.New("telegram rejected message")
		}
	case ChannelWebhook:
		// Any 2xx response is accepted for generic webhooks.
	}
	return nil
}

func (s *Service) listNotificationChannelsTx(ctx context.Context, tx pgx.Tx, orgID string) ([]NotificationChannelSummary, error) {
	rows, err := tx.Query(ctx, `SELECT id::text,name,kind,enabled,config_ciphertext,last_test_status,last_test_error,last_tested_at,created_at,updated_at FROM mcpguard.notification_channels WHERE org_id=$1 ORDER BY created_at ASC,id ASC LIMIT 100`, orgID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []NotificationChannelSummary{}
	for rows.Next() {
		var item NotificationChannelSummary
		var cipher []byte
		if err := rows.Scan(&item.ID, &item.Name, &item.Kind, &item.Enabled, &cipher, &item.LastTestStatus, &item.LastTestError, &item.LastTestedAt, &item.CreatedAt, &item.UpdatedAt); err != nil {
			return nil, err
		}
		var cfg channelSecretConfig
		if plain, err := s.Store.Vault.Open(cipher, channelVaultBinding(orgID, item.ID)); err == nil {
			if json.Unmarshal(plain, &cfg) == nil {
				item.HasSecret = cfg.Secret != ""
				item.TargetHint = maskChannelTarget(item.Kind, cfg)
			}
		}
		if item.TargetHint == "" {
			item.TargetHint = "已加密存储"
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

func (s *Service) ListNotificationChannels(ctx context.Context, p metadata.Principal) ([]NotificationChannelSummary, error) {
	tx, err := s.Store.Pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer rollback(tx)
	if _, err := s.current(ctx, tx, p); err != nil {
		return nil, err
	}
	if !s.isAdmin(ctx, tx, p) {
		return nil, ErrDenied
	}
	return s.listNotificationChannelsTx(ctx, tx, p.OrgID)
}

func (s *Service) CreateNotificationChannel(ctx context.Context, p metadata.Principal, name, kind string, enabled bool, cfg channelSecretConfig, allowLoopback bool) (NotificationChannelSummary, error) {
	name = strings.TrimSpace(name)
	kind = strings.TrimSpace(strings.ToLower(kind))
	if name == "" || len([]rune(name)) > 100 {
		return NotificationChannelSummary{}, ErrInput
	}
	if err := validateChannelConfig(kind, cfg, allowLoopback); err != nil {
		return NotificationChannelSummary{}, ErrInput
	}
	tx, err := s.Store.Pool.Begin(ctx)
	if err != nil {
		return NotificationChannelSummary{}, err
	}
	defer rollback(tx)
	if _, err := s.current(ctx, tx, p); err != nil {
		return NotificationChannelSummary{}, err
	}
	if !s.isAdmin(ctx, tx, p) {
		return NotificationChannelSummary{}, ErrDenied
	}
	id := uuid.NewString()
	rawCfg, err := json.Marshal(cfg)
	if err != nil {
		return NotificationChannelSummary{}, ErrInput
	}
	cipher := s.Store.Vault.Seal(rawCfg, channelVaultBinding(p.OrgID, id))
	var createdAt, updatedAt time.Time
	err = tx.QueryRow(ctx, `INSERT INTO mcpguard.notification_channels(org_id,id,name,kind,enabled,config_ciphertext) VALUES($1,$2,$3,$4,$5,$6) RETURNING created_at,updated_at`, p.OrgID, id, name, kind, enabled, cipher).Scan(&createdAt, &updatedAt)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return NotificationChannelSummary{}, ErrConflict
		}
		return NotificationChannelSummary{}, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO mcpguard.managed_audit(id,org_id,principal_id,event_type) VALUES($1,$2,$3,'NOTIFY_CHANNEL_CREATED')`, uuid.NewString(), p.OrgID, p.ID); err != nil {
		return NotificationChannelSummary{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return NotificationChannelSummary{}, err
	}
	return NotificationChannelSummary{
		ID:             id,
		Name:           name,
		Kind:           kind,
		Enabled:        enabled,
		HasSecret:      cfg.Secret != "",
		TargetHint:     maskChannelTarget(kind, cfg),
		LastTestStatus: "NOT_TESTED",
		LastTestError:  "",
		CreatedAt:      createdAt,
		UpdatedAt:      updatedAt,
	}, nil
}

func (s *Service) UpdateNotificationChannel(ctx context.Context, p metadata.Principal, id string, patch map[string]any, allowLoopback bool) (NotificationChannelSummary, error) {
	if _, err := uuid.Parse(id); err != nil {
		return NotificationChannelSummary{}, ErrInput
	}
	tx, err := s.Store.Pool.Begin(ctx)
	if err != nil {
		return NotificationChannelSummary{}, err
	}
	defer rollback(tx)
	if _, err := s.current(ctx, tx, p); err != nil {
		return NotificationChannelSummary{}, err
	}
	if !s.isAdmin(ctx, tx, p) {
		return NotificationChannelSummary{}, ErrDenied
	}
	var curName, curKind, lastStatus, lastError string
	var curEnabled bool
	var curCipher []byte
	var lastTestedAt *time.Time
	var createdAt time.Time
	err = tx.QueryRow(ctx, `SELECT name,kind,enabled,config_ciphertext,last_test_status,last_test_error,last_tested_at,created_at FROM mcpguard.notification_channels WHERE org_id=$1 AND id=$2 FOR UPDATE`, p.OrgID, id).Scan(&curName, &curKind, &curEnabled, &curCipher, &lastStatus, &lastError, &lastTestedAt, &createdAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return NotificationChannelSummary{}, ErrInput
	}
	if err != nil {
		return NotificationChannelSummary{}, err
	}
	plain, err := s.Store.Vault.Open(curCipher, channelVaultBinding(p.OrgID, id))
	if err != nil {
		return NotificationChannelSummary{}, err
	}
	var cfg channelSecretConfig
	if err := json.Unmarshal(plain, &cfg); err != nil {
		return NotificationChannelSummary{}, err
	}
	nextName := curName
	if rawName, ok := patch["name"]; ok {
		sName, ok := rawName.(string)
		sName = strings.TrimSpace(sName)
		if !ok || sName == "" || len([]rune(sName)) > 100 {
			return NotificationChannelSummary{}, ErrInput
		}
		nextName = sName
	}
	nextEnabled := curEnabled
	if rawEnabled, ok := patch["enabled"]; ok {
		b, ok := rawEnabled.(bool)
		if !ok {
			return NotificationChannelSummary{}, ErrInput
		}
		nextEnabled = b
	}
	if v := strings.TrimSpace(text(patch, "webhookUrl")); v != "" {
		cfg.WebhookURL = v
	}
	if rawSecret, ok := patch["secret"]; ok {
		sec, ok := rawSecret.(string)
		if !ok {
			return NotificationChannelSummary{}, ErrInput
		}
		if sec != "" {
			cfg.Secret = sec
		}
	}
	if rawClear, ok := patch["clearSecret"].(bool); ok && rawClear {
		cfg.Secret = ""
	}
	if v := strings.TrimSpace(text(patch, "botToken")); v != "" {
		cfg.BotToken = v
	}
	if v := strings.TrimSpace(text(patch, "chatId")); v != "" {
		cfg.ChatID = v
	}
	if err := validateChannelConfig(curKind, cfg, allowLoopback); err != nil {
		return NotificationChannelSummary{}, ErrInput
	}
	rawCfg, err := json.Marshal(cfg)
	if err != nil {
		return NotificationChannelSummary{}, ErrInput
	}
	nextCipher := s.Store.Vault.Seal(rawCfg, channelVaultBinding(p.OrgID, id))
	var updatedAt time.Time
	err = tx.QueryRow(ctx, `UPDATE mcpguard.notification_channels SET name=$3,enabled=$4,config_ciphertext=$5,updated_at=now() WHERE org_id=$1 AND id=$2 RETURNING updated_at`, p.OrgID, id, nextName, nextEnabled, nextCipher).Scan(&updatedAt)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return NotificationChannelSummary{}, ErrConflict
		}
		return NotificationChannelSummary{}, err
	}
	if _, err := tx.Exec(ctx, `INSERT INTO mcpguard.managed_audit(id,org_id,principal_id,event_type) VALUES($1,$2,$3,'NOTIFY_CHANNEL_UPDATED')`, uuid.NewString(), p.OrgID, p.ID); err != nil {
		return NotificationChannelSummary{}, err
	}
	if err := tx.Commit(ctx); err != nil {
		return NotificationChannelSummary{}, err
	}
	return NotificationChannelSummary{
		ID:             id,
		Name:           nextName,
		Kind:           curKind,
		Enabled:        nextEnabled,
		HasSecret:      cfg.Secret != "",
		TargetHint:     maskChannelTarget(curKind, cfg),
		LastTestStatus: lastStatus,
		LastTestError:  lastError,
		LastTestedAt:   lastTestedAt,
		CreatedAt:      createdAt,
		UpdatedAt:      updatedAt,
	}, nil
}

func (s *Service) DeleteNotificationChannel(ctx context.Context, p metadata.Principal, id string) error {
	if _, err := uuid.Parse(id); err != nil {
		return ErrInput
	}
	tx, err := s.Store.Pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer rollback(tx)
	if _, err := s.current(ctx, tx, p); err != nil {
		return err
	}
	if !s.isAdmin(ctx, tx, p) {
		return ErrDenied
	}
	tag, err := tx.Exec(ctx, `DELETE FROM mcpguard.notification_channels WHERE org_id=$1 AND id=$2`, p.OrgID, id)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return ErrInput
	}
	if _, err := tx.Exec(ctx, `INSERT INTO mcpguard.managed_audit(id,org_id,principal_id,event_type) VALUES($1,$2,$3,'NOTIFY_CHANNEL_DELETED')`, uuid.NewString(), p.OrgID, p.ID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

func (s *Service) TestNotificationChannel(ctx context.Context, p metadata.Principal, id string, client *http.Client) (map[string]any, error) {
	if _, err := uuid.Parse(id); err != nil {
		return nil, ErrInput
	}
	tx, err := s.Store.Pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer rollback(tx)
	if _, err := s.current(ctx, tx, p); err != nil {
		return nil, err
	}
	if !s.isAdmin(ctx, tx, p) {
		return nil, ErrDenied
	}
	var kind string
	var cipher []byte
	err = tx.QueryRow(ctx, `SELECT kind,config_ciphertext FROM mcpguard.notification_channels WHERE org_id=$1 AND id=$2`, p.OrgID, id).Scan(&kind, &cipher)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrInput
	}
	if err != nil {
		return nil, err
	}
	if err := tx.Rollback(ctx); err != nil {
		return nil, err
	}

	plain, err := s.Store.Vault.Open(cipher, channelVaultBinding(p.OrgID, id))
	if err != nil {
		return nil, err
	}
	var cfg channelSecretConfig
	if err := json.Unmarshal(plain, &cfg); err != nil {
		return nil, err
	}
	if client == nil {
		client = newNotificationHTTPClient(false)
	}
	sendCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	sendErr := deliverToChannel(sendCtx, client, kind, cfg, ApprovalNotice{
		Event:      "TEST",
		ConsoleURL: s.Origin + "/web/",
	}, time.Now())
	cancel()

	status := "PASSED"
	errMsg := ""
	if sendErr != nil {
		status = "FAILED"
		errMsg = sendErr.Error()
		if len(errMsg) > 200 {
			errMsg = errMsg[:200]
		}
	}
	tx2, err := s.Store.Pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer rollback(tx2)
	var testedAt time.Time
	if err := tx2.QueryRow(ctx, `UPDATE mcpguard.notification_channels SET last_test_status=$3,last_test_error=$4,last_tested_at=now(),updated_at=now() WHERE org_id=$1 AND id=$2 RETURNING last_tested_at`, p.OrgID, id, status, errMsg).Scan(&testedAt); err != nil {
		return nil, err
	}
	if _, err := tx2.Exec(ctx, `INSERT INTO mcpguard.managed_audit(id,org_id,principal_id,event_type) VALUES($1,$2,$3,'NOTIFY_CHANNEL_TESTED')`, uuid.NewString(), p.OrgID, p.ID); err != nil {
		return nil, err
	}
	if err := tx2.Commit(ctx); err != nil {
		return nil, err
	}
	return map[string]any{
		"ok":       sendErr == nil,
		"status":   status,
		"error":    errMsg,
		"testedAt": testedAt,
	}, nil
}

func (c *Console) handleNotificationChannelsAPI(w http.ResponseWriter, r *http.Request, p metadata.Principal, path string) bool {
	if path != "notification-channels" && !strings.HasPrefix(path, "notification-channels/") {
		return false
	}
	allowLoopback := c.Notifications != nil && c.Notifications.allowLoopback
	if path == "notification-channels" {
		switch r.Method {
		case http.MethodGet:
			list, err := c.Service.ListNotificationChannels(r.Context(), p)
			if err != nil {
				safeHTTPError(w, err)
				return true
			}
			jsonReply(w, map[string]any{"channels": list})
			return true
		case http.MethodPost:
			v, err := readObject(w, r)
			if err != nil {
				safeHTTPError(w, ErrInput)
				return true
			}
			enabled := true
			if raw, ok := v["enabled"]; ok {
				b, ok := raw.(bool)
				if !ok {
					safeHTTPError(w, ErrInput)
					return true
				}
				enabled = b
			}
			cfg := channelSecretConfig{
				WebhookURL: strings.TrimSpace(text(v, "webhookUrl")),
				Secret:     text(v, "secret"),
				BotToken:   strings.TrimSpace(text(v, "botToken")),
				ChatID:     strings.TrimSpace(text(v, "chatId")),
			}
			item, err := c.Service.CreateNotificationChannel(r.Context(), p, text(v, "name"), text(v, "kind"), enabled, cfg, allowLoopback)
			if err != nil {
				safeHTTPError(w, err)
				return true
			}
			w.WriteHeader(http.StatusCreated)
			jsonReply(w, map[string]any{"channel": item})
			return true
		}
		return false
	}

	rest := strings.TrimPrefix(path, "notification-channels/")
	if r.Method == http.MethodPost && strings.HasSuffix(rest, "/test") {
		id := strings.TrimSuffix(rest, "/test")
		if strings.Contains(id, "/") {
			return false
		}
		var client *http.Client
		if c.Notifications != nil {
			client = c.Notifications.client
		}
		res, err := c.Service.TestNotificationChannel(r.Context(), p, id, client)
		if err != nil {
			safeHTTPError(w, err)
			return true
		}
		jsonReply(w, res)
		return true
	}
	if strings.Contains(rest, "/") {
		return false
	}
	switch r.Method {
	case http.MethodPatch:
		v, err := readObject(w, r)
		if err != nil {
			safeHTTPError(w, ErrInput)
			return true
		}
		item, err := c.Service.UpdateNotificationChannel(r.Context(), p, rest, v, allowLoopback)
		if err != nil {
			safeHTTPError(w, err)
			return true
		}
		jsonReply(w, map[string]any{"channel": item})
		return true
	case http.MethodDelete:
		if err := c.Service.DeleteNotificationChannel(r.Context(), p, rest); err != nil {
			safeHTTPError(w, err)
			return true
		}
		jsonReply(w, map[string]any{"deleted": true})
		return true
	}
	return false
}
