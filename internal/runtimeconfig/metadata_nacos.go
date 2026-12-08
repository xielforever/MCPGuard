package runtimeconfig

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

const nacosMetadataTimeout = 8 * time.Second
const nacosResponseLimit = 64 << 10
const nacosAttempts = 3

var nacosRetryDelay = 200 * time.Millisecond

func loadMetadataDSN(ctx context.Context) (string, error) {
	dsn := os.Getenv("MCPGUARD_METADATA_DSN")
	switch os.Getenv("ZHIQI_METADATA_SOURCE") {
	case "", "env":
		if dsn == "" {
			return "", errors.New("MCPGUARD_METADATA_DSN is required")
		}
		return dsn, nil
	case "nacos":
		if dsn != "" {
			return "", errors.New("unset MCPGUARD_METADATA_DSN when ZHIQI_METADATA_SOURCE=nacos")
		}
		return loadNacosMetadataDSN(ctx)
	default:
		return "", errors.New("ZHIQI_METADATA_SOURCE must be empty, env or nacos")
	}
}

func loadNacosMetadataDSN(ctx context.Context) (string, error) {
	endpoint, err := url.Parse(os.Getenv("ZHIQI_NACOS_URL"))
	if err != nil || endpoint.Hostname() == "" || endpoint.User != nil ||
		endpoint.RawQuery != "" || endpoint.ForceQuery || endpoint.Fragment != "" ||
		(endpoint.Scheme != "http" && endpoint.Scheme != "https") {
		return "", errors.New("ZHIQI_NACOS_URL must be an HTTP(S) address without credentials, query or fragment")
	}
	if endpoint.Path == "" {
		endpoint.Path = "/nacos"
	}
	namespace := strings.TrimSpace(os.Getenv("ZHIQI_NACOS_NAMESPACE_ID"))
	group := strings.TrimSpace(os.Getenv("ZHIQI_NACOS_GROUP"))
	dataID := strings.TrimSpace(os.Getenv("ZHIQI_NACOS_DATA_ID"))
	nacosUser := strings.TrimSpace(os.Getenv("ZHIQI_NACOS_USERNAME"))
	nacosPassword := os.Getenv("ZHIQI_NACOS_PASSWORD")
	caFile := strings.TrimSpace(os.Getenv("ZHIQI_METADATA_CA_FILE"))
	if namespace == "" || group == "" || dataID == "" || nacosUser == "" || nacosPassword == "" || caFile == "" {
		return "", errors.New("Nacos namespace, group, data ID, login and database CA file are required")
	}

	ctx, cancel := context.WithTimeout(ctx, nacosMetadataTimeout)
	defer cancel()
	// Configuration is fetched directly from the chosen Nacos service. In
	// particular, a redirect must not forward the login or token elsewhere.
	client := &http.Client{
		Transport: &http.Transport{},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	defer client.CloseIdleConnections()

	form := url.Values{"username": {nacosUser}, "password": {nacosPassword}}
	loginURL := endpoint.JoinPath("v3/auth/user/login")
	var login struct {
		AccessToken string `json:"accessToken"`
		GlobalAdmin bool   `json:"globalAdmin"`
	}
	if !retryNacos(func() bool {
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, loginURL.String(), strings.NewReader(form.Encode()))
		if err != nil {
			return false
		}
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		var attempt struct {
			AccessToken string `json:"accessToken"`
			GlobalAdmin bool   `json:"globalAdmin"`
		}
		if !readNacosJSON(client, request, &attempt) || strings.TrimSpace(attempt.AccessToken) == "" {
			return false
		}
		login = attempt
		return true
	}) {
		return "", errors.New("Nacos metadata login failed")
	}
	if login.GlobalAdmin {
		return "", errors.New("Nacos metadata login requires a configuration reader")
	}

	configURL := endpoint.JoinPath("v3/client/cs/config")
	configURL.RawQuery = url.Values{"namespaceId": {namespace}, "groupName": {group}, "dataId": {dataID}}.Encode()
	var response struct {
		Code *int `json:"code"`
		Data struct {
			Content string `json:"content"`
		} `json:"data"`
	}
	if !retryNacos(func() bool {
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, configURL.String(), nil)
		if err != nil {
			return false
		}
		request.Header.Set("accessToken", login.AccessToken)
		var attempt struct {
			Code *int `json:"code"`
			Data struct {
				Content string `json:"content"`
			} `json:"data"`
		}
		if !readNacosJSON(client, request, &attempt) || attempt.Code == nil || *attempt.Code != 0 {
			return false
		}
		response = attempt
		return true
	}) {
		return "", errors.New("Nacos metadata configuration could not be read")
	}

	var config struct {
		Host     string `json:"host"`
		Port     int    `json:"port"`
		Database string `json:"database"`
		Username string `json:"username"`
	}
	if err := json.Unmarshal([]byte(response.Data.Content), &config); err != nil {
		return "", errors.New("Nacos metadata configuration must be a JSON object")
	}
	host := strings.TrimSpace(config.Host)
	database := strings.TrimSpace(config.Database)
	if database == "" {
		database = strings.TrimSpace(os.Getenv("ZHIQI_METADATA_DATABASE"))
	}
	password := os.Getenv("ZHIQI_METADATA_PASSWORD")
	port := ""
	if config.Port > 0 {
		port = strconv.Itoa(config.Port)
	} else {
		port = os.Getenv("ZHIQI_METADATA_PORT")
		if port == "" {
			port = "5432"
		}
	}
	if n, err := strconv.ParseUint(port, 10, 16); err != nil || n == 0 {
		return "", errors.New("Nacos metadata port must be a valid TCP port")
	}
	if !validMetadataHost(host) || strings.TrimSpace(config.Username) == "" || database == "" {
		return "", errors.New("Nacos metadata configuration requires host, database and username")
	}
	if password == "" {
		return "", errors.New("ZHIQI_METADATA_PASSWORD is required")
	}
	query := url.Values{"sslmode": {"verify-ca"}, "sslrootcert": {caFile}}
	postgresURL := url.URL{
		Scheme:   "postgresql",
		User:     url.UserPassword(config.Username, password),
		Host:     net.JoinHostPort(host, port),
		Path:     "/" + database,
		RawPath:  "/" + url.PathEscape(database),
		RawQuery: query.Encode(),
	}
	return postgresURL.String(), nil
}

func retryNacos(fn func() bool) bool {
	for attempt := 0; attempt < nacosAttempts; attempt++ {
		if fn() {
			return true
		}
		if attempt+1 < nacosAttempts {
			time.Sleep(nacosRetryDelay * time.Duration(1<<attempt))
		}
	}
	return false
}

func validMetadataHost(host string) bool {
	if host == "" {
		return false
	}
	if address, err := netip.ParseAddr(host); err == nil {
		return address.Zone() == ""
	}
	if len(host) > 253 {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, r := range label {
			if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-') {
				return false
			}
		}
	}
	return true
}

func readNacosJSON(client *http.Client, request *http.Request, out any) bool {
	response, err := client.Do(request)
	if err != nil {
		return false
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return false
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, nacosResponseLimit+1))
	return err == nil && len(body) <= nacosResponseLimit && json.Unmarshal(body, out) == nil
}
