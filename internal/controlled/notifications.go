package controlled

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
)

// Outbound approval notifications never carry approval credentials or business
// payloads. The browser decision endpoint remains independently authenticated.
// A leased outbox is at-least-once: a crash after delivery can produce a
// duplicate notice.
type NotificationConfig struct{ OrgID, BotToken, ChatID, TestOrigin string }
type Notifier struct {
	service       *Service
	cfg           NotificationConfig
	client        *http.Client
	allowLoopback bool
}

func OpenNotifier(s *Service, path string) (*Notifier, error) {
	n := &Notifier{service: s, client: newNotificationHTTPClient(false)}
	if path == "" {
		return n, nil
	}
	b, e := os.ReadFile(path)
	if e != nil {
		return nil, errors.New("notification configuration unavailable")
	}
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if e = d.Decode(&n.cfg); e != nil {
		return nil, errors.New("invalid notification configuration")
	}
	if n.cfg.BotToken == "" || n.cfg.ChatID == "" || n.cfg.OrgID == "" || strings.ContainsAny(n.cfg.BotToken, "/ ?#\r\n") {
		return nil, errors.New("Telegram requires a bot token and chat ID")
	}
	if n.cfg.TestOrigin != "" {
		u, e := url.Parse(n.cfg.TestOrigin)
		if e != nil || u.Scheme != "http" || !loopbackAddress(u.Host) || u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
			return nil, errors.New("notification test receiver must be a loopback origin")
		}
		n.allowLoopback = true
		n.client = newNotificationHTTPClient(true)
	}
	return n, nil
}

func (n *Notifier) Configured() bool { return n != nil && n.cfg.BotToken != "" }

func (n *Notifier) ConfiguredForOrg(ctx context.Context, orgID string) bool {
	if n == nil {
		return false
	}
	if n.cfg.BotToken != "" && (n.cfg.OrgID == "" || n.cfg.OrgID == orgID) {
		return true
	}
	if n.service == nil || n.service.Store == nil || orgID == "" {
		return false
	}
	var exists bool
	if err := n.service.Store.Pool.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM mcpguard.notification_channels WHERE org_id=$1 AND enabled)`, orgID).Scan(&exists); err != nil {
		return false
	}
	return exists
}

type loadedChannel struct {
	id   string
	name string
	kind string
	cfg  channelSecretConfig
}

func (n *Notifier) loadOrgChannels(ctx context.Context, orgID string) ([]loadedChannel, error) {
	out := []loadedChannel{}
	if n.cfg.BotToken != "" && n.cfg.OrgID == orgID {
		out = append(out, loadedChannel{
			id:   "legacy-telegram",
			name: "Telegram (static)",
			kind: ChannelTelegram,
			cfg: channelSecretConfig{
				BotToken:  n.cfg.BotToken,
				ChatID:    n.cfg.ChatID,
				APIOrigin: n.cfg.TestOrigin,
			},
		})
	}
	rows, err := n.service.Store.Pool.Query(ctx, `SELECT id::text,name,kind,config_ciphertext FROM mcpguard.notification_channels WHERE org_id=$1 AND enabled ORDER BY created_at ASC,id ASC LIMIT 50`, orgID)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var id, name, kind string
		var cipher []byte
		if err := rows.Scan(&id, &name, &kind, &cipher); err != nil {
			return out, err
		}
		plain, err := n.service.Store.Vault.Open(cipher, channelVaultBinding(orgID, id))
		if err != nil {
			continue
		}
		var cfg channelSecretConfig
		if json.Unmarshal(plain, &cfg) != nil {
			continue
		}
		out = append(out, loadedChannel{id: id, name: name, kind: kind, cfg: cfg})
	}
	return out, rows.Err()
}

const maxConcurrentChannelDeliveries = 8

func fanOutDeliver(ctx context.Context, client *http.Client, channels []loadedChannel, notice ApprovalNotice, now time.Time) (bool, string) {
	if len(channels) == 0 {
		return false, "no enabled notification channels"
	}
	var succeeded atomic.Int32
	errs := make([]string, len(channels))
	sem := make(chan struct{}, maxConcurrentChannelDeliveries)
	var wg sync.WaitGroup
	for i, ch := range channels {
		wg.Add(1)
		go func(idx int, target loadedChannel) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
				defer func() { <-sem }()
			case <-ctx.Done():
				errs[idx] = target.kind + ":context canceled"
				return
			}
			sendCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
			err := deliverToChannel(sendCtx, client, target.kind, target.cfg, notice, now)
			cancel()
			if err == nil {
				succeeded.Add(1)
			} else {
				errs[idx] = target.kind + ":" + err.Error()
			}
		}(i, ch)
	}
	wg.Wait()
	var compact []string
	for _, e := range errs {
		if e != "" {
			compact = append(compact, e)
		}
	}
	errSummary := strings.Join(compact, "; ")
	if len(errSummary) > 240 {
		errSummary = errSummary[:240]
	}
	return succeeded.Load() > 0, errSummary
}

func (n *Notifier) sendAll(ctx context.Context, orgID string, notice ApprovalNotice) (bool, string) {
	channels, err := n.loadOrgChannels(ctx, orgID)
	if err != nil || len(channels) == 0 {
		return false, "no enabled notification channels"
	}
	return fanOutDeliver(ctx, n.client, channels, notice, time.Now())
}

func (n *Notifier) Deliver(ctx context.Context) error {
	if n == nil || n.service == nil || n.service.Store == nil {
		return nil
	}
	staticOrg := ""
	if n.cfg.BotToken != "" {
		staticOrg = n.cfg.OrgID
	}
	// Mark expired/superseded or exhausted outbox rows for any org with active channels or static Telegram config.
	_, e := n.service.Store.Pool.Exec(ctx, `UPDATE mcpguard.notification_outbox o SET state=CASE WHEN o.attempts>=5 THEN 'FAILED' ELSE 'SUPERSEDED' END FROM mcpguard.managed_actions a WHERE (a.org_id,a.id)=(o.org_id,o.action_id) AND o.state IN ('PENDING','SENDING') AND ((o.org_id::text=$1 AND $1<>'') OR EXISTS(SELECT 1 FROM mcpguard.notification_channels ch WHERE ch.org_id=o.org_id AND ch.enabled)) AND ((o.state='SENDING' AND o.lease_until<clock_timestamp() AND o.attempts>=5) OR (a.state<>'PENDING_APPROVAL' OR a.expires_at<=clock_timestamp()))`, staticOrg)
	if e != nil {
		return e
	}
	// No execution work is performed by this worker, only safe notifications.
	var org, id, actionID, toolName, resourceName, requesterName string
	var attempts int
	var expiresAt time.Time
	e = n.service.Store.Pool.QueryRow(ctx, `WITH candidate AS (SELECT o.org_id,o.id,a.tool_name,a.resource_name,coalesce(p.display_name,'') AS requester_name,a.expires_at FROM mcpguard.notification_outbox o JOIN mcpguard.managed_actions a ON (a.org_id,a.id)=(o.org_id,o.action_id) LEFT JOIN mcpguard.principals p ON (p.org_id,p.id)=(a.org_id,a.principal_id) WHERE ((o.org_id::text=$1 AND $1<>'') OR EXISTS(SELECT 1 FROM mcpguard.notification_channels ch WHERE ch.org_id=o.org_id AND ch.enabled)) AND ((o.state='PENDING' AND o.next_at<=clock_timestamp()) OR (o.state='SENDING' AND o.lease_until<clock_timestamp())) AND o.attempts<5 AND a.state='PENDING_APPROVAL' AND a.expires_at>clock_timestamp() ORDER BY o.next_at FOR UPDATE OF o SKIP LOCKED LIMIT 1) UPDATE mcpguard.notification_outbox o SET state='SENDING',attempts=attempts+1,lease_until=clock_timestamp()+interval '15 seconds' FROM candidate c WHERE (o.org_id,o.id)=(c.org_id,c.id) RETURNING o.org_id::text,o.id::text,o.action_id::text,o.attempts,c.tool_name,c.resource_name,c.requester_name,c.expires_at`, staticOrg).Scan(&org, &id, &actionID, &attempts, &toolName, &resourceName, &requesterName, &expiresAt)
	if e != nil {
		if errors.Is(e, pgx.ErrNoRows) {
			return nil
		}
		return e
	}
	ok, errSummary := n.sendAll(ctx, org, ApprovalNotice{
		Event:      "APPROVAL_REQUIRED",
		ActionID:   actionID,
		ToolName:   toolName,
		Resource:   resourceName,
		Requester:  requesterName,
		ExpiresAt:  expiresAt,
		ConsoleURL: n.service.Origin + "/web/#action=" + actionID,
	})
	state := "SENT"
	if !ok {
		state = "PENDING"
		if attempts >= 5 {
			state = "FAILED"
		}
	}
	finish, done := context.WithTimeout(context.Background(), 2*time.Second)
	defer done()
	_, e = n.service.Store.Pool.Exec(finish, `UPDATE mcpguard.notification_outbox SET state=$3,next_at=clock_timestamp()+make_interval(secs=>$4),lease_until=NULL,last_error=$6 WHERE org_id=$1 AND id=$2 AND state='SENDING' AND attempts=$5`, org, id, state, 1<<attempts, attempts, errSummary)
	return e
}
