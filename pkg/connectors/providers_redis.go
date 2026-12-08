package connectors

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	maxRedisValue    = 16 << 10
	maxRedisScanKeys = 100
)

func (p *Providers) dialRedis(ctx context.Context, def Definition) (net.Conn, *bufio.Reader, func(), error) {
	config := def.Config
	clientTLS, err := p.tlsConfig(config.Host, config)
	if err != nil {
		return nil, nil, nil, err
	}
	raw, err := p.policy.DialContext(ctx, "tcp", net.JoinHostPort(config.Host, strconv.Itoa(config.Port)))
	if err != nil {
		if errors.Is(err, ErrEgressDenied) {
			return nil, nil, nil, ErrEgressDenied
		}
		if errors.Is(err, ErrDenied) {
			return nil, nil, nil, ErrDenied
		}
		return nil, nil, nil, ErrUnavailable
	}
	stop := context.AfterFunc(ctx, func() { _ = raw.Close() })
	cleanup := func() {
		stop()
		_ = raw.Close()
	}
	deadline, _ := ctx.Deadline()
	if raw.SetDeadline(deadline) != nil {
		cleanup()
		return nil, nil, nil, ErrUnavailable
	}
	conn := raw
	if clientTLS != nil {
		secure := tls.Client(raw, clientTLS)
		if secure.HandshakeContext(ctx) != nil {
			cleanup()
			return nil, nil, nil, ErrTLSError
		}
		conn = secure
	}
	reader := bufio.NewReaderSize(conn, 1024)
	if err := redisAuthenticate(conn, reader, def.Credentials.Username, def.Credentials.Secret); err != nil {
		cleanup()
		return nil, nil, nil, err
	}
	return conn, reader, cleanup, nil
}

func (p *Providers) getKey(ctx context.Context, def Definition, key string) (any, error) {
	conn, reader, cleanup, err := p.dialRedis(ctx, def)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	if writeRedisCommand(conn, "GET", key) != nil {
		return nil, ErrUnavailable
	}
	value, err := redisBulk(reader)
	if err != nil {
		return nil, err
	}
	out := GetKeyResult{Key: key, Found: value != nil}
	if out.Found {
		text := string(value)
		out.Encoding = "utf8"
		if !utf8.Valid(value) {
			text = base64.StdEncoding.EncodeToString(value)
			out.Encoding = "base64"
		}
		out.Value = &text
	}
	return out, nil
}

func (p *Providers) keyType(ctx context.Context, def Definition, key string) (any, error) {
	conn, reader, cleanup, err := p.dialRedis(ctx, def)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	if writeRedisCommand(conn, "TYPE", key) != nil {
		return nil, ErrUnavailable
	}
	line, err := redisLine(reader)
	if err != nil {
		return nil, err
	}
	if !strings.HasPrefix(line, "+") {
		return nil, ErrUnavailable
	}
	return KeyTypeResult{Key: key, Type: line[1:]}, nil
}

func (p *Providers) keyTTL(ctx context.Context, def Definition, key string) (any, error) {
	conn, reader, cleanup, err := p.dialRedis(ctx, def)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	if writeRedisCommand(conn, "TTL", key) != nil {
		return nil, ErrUnavailable
	}
	line, err := redisLine(reader)
	if err != nil {
		return nil, err
	}
	if !strings.HasPrefix(line, ":") {
		return nil, ErrUnavailable
	}
	ttl, err := strconv.ParseInt(line[1:], 10, 64)
	if err != nil {
		return nil, ErrUnavailable
	}
	return KeyTTLResult{Key: key, TTLSeconds: ttl}, nil
}

func (p *Providers) scanKeys(ctx context.Context, def Definition, pattern string, count int) (any, error) {
	prefix := def.Config.KeyPrefix
	if prefix == "" {
		return nil, ErrDenied
	}
	if pattern == "" {
		pattern = prefix + "*"
	}
	if !validText(pattern, MaxRedisKeyBytes) || !strings.HasPrefix(pattern, prefix) {
		return nil, ErrDenied
	}
	if count <= 0 {
		count = 50
	}
	if count > maxRedisScanKeys {
		return nil, ErrInput
	}
	conn, reader, cleanup, err := p.dialRedis(ctx, def)
	if err != nil {
		return nil, err
	}
	defer cleanup()
	if writeRedisCommand(conn, "SCAN", "0", "MATCH", pattern, "COUNT", strconv.Itoa(count)) != nil {
		return nil, ErrUnavailable
	}
	topLine, err := redisLine(reader)
	if err != nil || topLine != "*2" {
		if err != nil {
			return nil, err
		}
		return nil, ErrUnavailable
	}
	cursorBytes, err := redisBulk(reader)
	if err != nil {
		return nil, err
	}
	arrLine, err := redisLine(reader)
	if err != nil || !strings.HasPrefix(arrLine, "*") {
		if err != nil {
			return nil, err
		}
		return nil, ErrUnavailable
	}
	n, err := strconv.Atoi(arrLine[1:])
	if err != nil || n < 0 || n > maxRedisScanKeys*4 {
		return nil, ErrUnavailable
	}
	keys := make([]string, 0, min(n, count))
	truncated := string(cursorBytes) != "0"
	for i := 0; i < n; i++ {
		rawKey, err := redisBulk(reader)
		if err != nil {
			return nil, err
		}
		k := string(rawKey)
		if !strings.HasPrefix(k, prefix) {
			continue
		}
		if len(keys) < count {
			keys = append(keys, k)
		} else {
			truncated = true
		}
	}
	return ScanKeysResult{Prefix: prefix, Keys: keys, Truncated: truncated}, nil
}

func writeRedisCommand(w io.Writer, args ...string) error {
	var encoded bytes.Buffer
	fmt.Fprintf(&encoded, "*%d\r\n", len(args))
	for _, arg := range args {
		fmt.Fprintf(&encoded, "$%d\r\n%s\r\n", len(arg), arg)
	}
	_, err := io.Copy(w, &encoded)
	return err
}

func redisLine(r *bufio.Reader) (string, error) {
	line, err := r.ReadSlice('\n')
	if err != nil || len(line) < 3 || !bytes.HasSuffix(line, []byte("\r\n")) {
		return "", ErrUnavailable
	}
	result := string(line[:len(line)-2])
	if strings.HasPrefix(result, "-WRONGPASS ") || strings.HasPrefix(result, "-NOAUTH ") {
		return "", ErrAuthFailed
	}
	if strings.HasPrefix(result, "-NOPERM ") {
		return "", ErrDenied
	}
	return result, nil
}

func redisBulk(r *bufio.Reader) ([]byte, error) {
	line, err := redisLine(r)
	if err != nil {
		return nil, err
	}
	if !strings.HasPrefix(line, "$") {
		return nil, ErrUnavailable
	}
	count, err := strconv.Atoi(line[1:])
	if err != nil || count < -1 || count > maxRedisValue {
		return nil, ErrUnavailable
	}
	if count == -1 {
		return nil, nil
	}
	value := make([]byte, count+2)
	if _, err := io.ReadFull(r, value); err != nil || string(value[count:]) != "\r\n" {
		return nil, ErrUnavailable
	}
	return value[:count], nil
}

// redisAuthenticate supports both Redis 6+ ACL (AUTH user pass) and Redis 5.x
// legacy password-only AUTH (AUTH pass) when username is empty or "default".
func redisAuthenticate(conn net.Conn, reader *bufio.Reader, username, secret string) error {
	if username == "" {
		if writeRedisCommand(conn, "AUTH", secret) != nil {
			return ErrUnavailable
		}
		ack, err := redisLine(reader)
		if err != nil {
			return err
		}
		if ack != "+OK" {
			return ErrUnavailable
		}
		return nil
	}
	if writeRedisCommand(conn, "AUTH", username, secret) != nil {
		return ErrUnavailable
	}
	ack, err := redisLine(reader)
	if err != nil {
		return err
	}
	if ack == "+OK" {
		return nil
	}
	// Redis 5.x rejects 2-arg AUTH with "-ERR wrong number of arguments" or syntax error.
	if username == "default" && strings.HasPrefix(ack, "-ERR ") {
		if writeRedisCommand(conn, "AUTH", secret) != nil {
			return ErrUnavailable
		}
		ack2, err := redisLine(reader)
		if err != nil {
			return err
		}
		if ack2 == "+OK" {
			return nil
		}
	}
	return ErrUnavailable
}
