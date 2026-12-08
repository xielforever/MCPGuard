package connectors

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"net"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/xielforever/MCPGuard/internal/jenkins"
)

const providerDeadline = 5 * time.Second

var (
	dnsLabel    = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	bearerToken = regexp.MustCompile(`^[A-Za-z0-9._~+/-]+=*$`)
)

// Providers applies endpoint and egress policy to stored connector scopes
// through a pluggable Provider Registry.
type Providers struct {
	policy   *EgressPolicy
	registry *Registry
	governor *Governor
}

func NewProviders(policy *EgressPolicy) *Providers {
	return &Providers{policy: policy, registry: DefaultRegistry(), governor: NewGovernor(DefaultGovernanceConfig())}
}

// NewProvidersWithRegistry constructs Providers backed by a custom Registry.
func NewProvidersWithRegistry(policy *EgressPolicy, registry *Registry) *Providers {
	if registry == nil {
		registry = DefaultRegistry()
	}
	return &Providers{policy: policy, registry: registry, governor: NewGovernor(DefaultGovernanceConfig())}
}

// Governor returns the per-connector runtime governor (concurrency, circuit breaker, metrics).
func (p *Providers) Governor() *Governor {
	if p == nil {
		return nil
	}
	return p.governor
}

func (p *Providers) Registry() *Registry {
	if p == nil {
		return nil
	}
	if p.registry == nil {
		return DefaultRegistry()
	}
	return p.registry
}

func validText(value string, maxBytes int) bool {
	return value != "" && len(value) <= maxBytes && utf8.ValidString(value) &&
		!strings.ContainsFunc(value, unicode.IsControl)
}

func dnsName(value string) bool {
	if len(value) > 253 || value == "" {
		return false
	}
	for _, label := range strings.Split(value, ".") {
		if !dnsLabel.MatchString(label) {
			return false
		}
	}
	return true
}

func normalizeHost(host string) (string, error) {
	host = strings.ToLower(strings.TrimSpace(host))
	if address, err := netip.ParseAddr(host); err == nil && address.Zone() == "" {
		return address.Unmap().String(), nil
	}
	if !dnsName(host) {
		return "", ErrInput
	}
	return host, nil
}

func loopbackHost(host string) bool {
	address, err := netip.ParseAddr(host)
	return err == nil && address.IsLoopback()
}

func httpEndpoint(value string) (*url.URL, string, error) {
	base, err := url.Parse(strings.TrimSpace(value))
	if err != nil || base.Opaque != "" || base.User != nil || base.RawQuery != "" || base.ForceQuery ||
		base.Fragment != "" || base.RawPath != "" || (base.Scheme != "https" && base.Scheme != "http") {
		return nil, "", ErrInput
	}
	host, err := normalizeHost(base.Hostname())
	if err != nil || (base.Scheme == "http" && !loopbackHost(host)) {
		return nil, "", ErrInput
	}
	port := base.Port()
	if port != "" {
		number, err := strconv.Atoi(port)
		if err != nil || number < 1 || number > 65535 {
			return nil, "", ErrInput
		}
		base.Host = net.JoinHostPort(host, strconv.Itoa(number))
	} else if strings.Contains(host, ":") {
		base.Host = "[" + host + "]"
	} else {
		base.Host = host
	}
	base.Path = strings.TrimSuffix(base.Path, "/")
	if base.Path != "" && !jenkins.ValidFolder(strings.TrimPrefix(base.Path, "/")) {
		return nil, "", ErrInput
	}
	return base, host, nil
}

// ValidateRaw dispatches configuration validation to the registered Provider
// for kind without contacting a backend or using any credential.
func (p *Providers) ValidateRaw(ctx context.Context, kind Kind, rawConfig json.RawMessage, credentials Credentials) (json.RawMessage, error) {
	if p == nil || p.policy == nil {
		return nil, ErrUnavailable
	}
	prov, ok := p.Registry().Get(kind)
	if !ok {
		return nil, ErrInput
	}
	ctx, cancel := context.WithTimeout(ctx, providerDeadline)
	defer cancel()
	return prov.Validate(ctx, p.policy, rawConfig, credentials)
}

// Validate normalizes the public fields of a built-in Config and validates
// egress without contacting a backend or using any credential.
func (p *Providers) Validate(ctx context.Context, kind Kind, config Config, credentials Credentials) (Config, error) {
	raw, err := json.Marshal(config)
	if err != nil {
		return Config{}, ErrInput
	}
	normalized, err := p.ValidateRaw(ctx, kind, raw, credentials)
	if err != nil {
		return Config{}, err
	}
	var out Config
	if err := json.Unmarshal(normalized, &out); err != nil {
		return Config{}, ErrInput
	}
	return out, nil
}

func (p *Providers) validateBuiltinConfig(ctx context.Context, kind Kind, config Config, credentials Credentials) (Config, error) {
	if p == nil || p.policy == nil {
		return Config{}, ErrUnavailable
	}
	if !validText(credentials.Secret, 8192) {
		return Config{}, ErrInput
	}
	if kind != Kubernetes && kind != Redis && !validText(credentials.Username, 256) {
		return Config{}, ErrInput
	}
	if kind == Redis && credentials.Username != "" && !validText(credentials.Username, 256) {
		return Config{}, ErrInput
	}
	if config.AllowBuilds && kind != Jenkins {
		return Config{}, ErrInput
	}
	if config.AllowRestarts && kind != Kubernetes {
		return Config{}, ErrInput
	}
	var host string
	switch kind {
	case PostgreSQL, MySQL, Redis:
		if config.BaseURL != "" || config.Folder != "" || config.Namespace != "" {
			return Config{}, ErrInput
		}
		var err error
		host, err = normalizeHost(config.Host)
		if err != nil || (!config.TLS && !loopbackHost(host)) || config.Port < 0 || config.Port > 65535 {
			return Config{}, ErrInput
		}
		config.Host = host
		switch kind {
		case PostgreSQL:
			if !validText(config.Database, 63) || !validText(config.Schema, 63) ||
				config.KeyPrefix != "" || config.ProbeKey != "" {
				return Config{}, ErrInput
			}
			if config.Port == 0 {
				config.Port = 5432
			}
		case MySQL:
			if !validMySQLTableName(config.Database) || config.Schema != "" || config.KeyPrefix != "" || config.ProbeKey != "" {
				return Config{}, ErrInput
			}
			if config.Port == 0 {
				config.Port = 3306
			}
		case Redis:
			if !validText(config.KeyPrefix, 256) || !validText(config.ProbeKey, MaxRedisKeyBytes) ||
				!strings.HasPrefix(config.ProbeKey, config.KeyPrefix) || config.Database != "" || config.Schema != "" {
				return Config{}, ErrInput
			}
			if config.Port == 0 {
				config.Port = 6379
			}
		}
	case Jenkins, Kubernetes:
		if config.Host != "" || config.Port != 0 || config.Database != "" || config.Schema != "" ||
			config.KeyPrefix != "" || config.ProbeKey != "" {
			return Config{}, ErrInput
		}
		base, endpointHost, err := httpEndpoint(config.BaseURL)
		if err != nil {
			return Config{}, err
		}
		host = endpointHost
		config.BaseURL = base.String()
		config.TLS = base.Scheme == "https"
		if kind == Jenkins {
			if config.Namespace != "" || (config.Folder != "/" && !jenkins.ValidFolder(config.Folder)) ||
				strings.Contains(credentials.Username, ":") || len(credentials.Secret) > 1024 {
				return Config{}, ErrInput
			}
		} else if config.Folder != "" || !dnsLabel.MatchString(config.Namespace) ||
			credentials.Username != "" || !bearerToken.MatchString(credentials.Secret) {
			return Config{}, ErrInput
		}
	default:
		return Config{}, ErrInput
	}
	if _, err := p.tlsConfig(host, config); err != nil {
		return Config{}, err
	}
	if _, err := p.policy.Resolve(ctx, host); err != nil {
		return Config{}, err
	}
	return config, nil
}

func (p *Providers) tlsConfig(host string, config Config) (*tls.Config, error) {
	if config.TLS {
		return p.policy.TLSConfig(host, config.CACertificate)
	}
	if !loopbackHost(host) || config.CACertificate != "" {
		return nil, ErrInput
	}
	return nil, nil
}

// ProbeDetail runs the registered provider's connectivity probe and returns a
// sanitized diagnostic code.
func (p *Providers) ProbeDetail(ctx context.Context, def Definition) ProbeResult {
	if p == nil || p.policy == nil {
		return ProbeResult{OK: false, Code: ProbeUnavailable}
	}
	prov, ok := p.Registry().Get(def.Type)
	if !ok {
		return ProbeResult{OK: false, Code: ProbeInvalidInput}
	}
	ctx, cancel := context.WithTimeout(ctx, providerDeadline)
	defer cancel()
	return prov.Probe(ctx, p.policy, def)
}

// Probe checks the backend by performing its scoped read.
func (p *Providers) Probe(ctx context.Context, def Definition) error {
	res := p.ProbeDetail(ctx, def)
	if res.OK {
		return nil
	}
	switch res.Code {
	case ProbeInvalidInput:
		return ErrInput
	case ProbeEgressDenied:
		return ErrEgressDenied
	case ProbeAuthFailed:
		return ErrAuthFailed
	case ProbeScopeDenied:
		return ErrDenied
	case ProbeTLSError:
		return ErrTLSError
	default:
		return ErrUnavailable
	}
}

// Execute dispatches an operation to the registered Provider using raw JSON arguments.
func (p *Providers) Execute(ctx context.Context, def Definition, operation string, rawArgs json.RawMessage) (any, error) {
	if p == nil || p.policy == nil {
		return nil, ErrUnavailable
	}
	prov, ok := p.Registry().Get(def.Type)
	if !ok {
		return nil, ErrInput
	}
	ctx, cancel := context.WithTimeout(ctx, providerDeadline)
	defer cancel()
	release, err := p.governor.Acquire(ctx, def.ID, def.Revision)
	if err != nil {
		return nil, err
	}
	out, err := prov.Execute(withGovernor(ctx, p.governor), p.policy, def, operation, rawArgs)
	release(err)
	return out, err
}

// Read returns the result type corresponding to the selected read operation.
func (p *Providers) Read(ctx context.Context, def Definition, operation string, arguments ReadInput) (any, error) {
	rawArgs, err := json.Marshal(arguments)
	if err != nil {
		return nil, ErrInput
	}
	return p.Execute(ctx, def, operation, rawArgs)
}

func (p *Providers) readBuiltin(ctx context.Context, def Definition, operation string, arguments ReadInput) (any, error) {
	if p == nil || p.policy == nil {
		return nil, ErrUnavailable
	}
	switch def.Type {
	case PostgreSQL:
		switch operation {
		case ListTables:
			if arguments == (ReadInput{}) {
				return p.listTables(ctx, def)
			}
		case ListColumns:
			if arguments == (ReadInput{Table: arguments.Table}) && arguments.Table != "" {
				return p.listPGColumns(ctx, def, arguments.Table)
			}
		case ReadOnlyQuery:
			if arguments == (ReadInput{SQL: arguments.SQL, Limit: arguments.Limit}) && arguments.SQL != "" {
				return p.queryPG(ctx, def, arguments.SQL, arguments.Limit)
			}
		}
	case MySQL:
		switch operation {
		case ListTables:
			if arguments == (ReadInput{}) {
				return p.readMySQLMetadata(ctx, def, "")
			}
		case ListColumns:
			if arguments == (ReadInput{Table: arguments.Table}) && validMySQLTableName(arguments.Table) {
				return p.readMySQLMetadata(ctx, def, arguments.Table)
			}
		case ReadOnlyQuery:
			if arguments == (ReadInput{SQL: arguments.SQL, Limit: arguments.Limit}) && arguments.SQL != "" {
				return p.queryMySQL(ctx, def, arguments.SQL, arguments.Limit)
			}
		}
	case Redis:
		switch operation {
		case GetKey, KeyType, KeyTTL:
			if arguments == (ReadInput{Key: arguments.Key}) && validText(arguments.Key, MaxRedisKeyBytes) {
				if !strings.HasPrefix(arguments.Key, def.Config.KeyPrefix) || def.Config.KeyPrefix == "" {
					return nil, ErrDenied
				}
				switch operation {
				case GetKey:
					return p.getKey(ctx, def, arguments.Key)
				case KeyType:
					return p.keyType(ctx, def, arguments.Key)
				case KeyTTL:
					return p.keyTTL(ctx, def, arguments.Key)
				}
			}
		case ScanKeys:
			if arguments == (ReadInput{Pattern: arguments.Pattern, Count: arguments.Count}) {
				return p.scanKeys(ctx, def, arguments.Pattern, arguments.Count)
			}
		}
	case Jenkins:
		if (operation == ListJobs && arguments == (ReadInput{})) ||
			(operation == DescribeJob && arguments == (ReadInput{JobRef: arguments.JobRef}) && validText(arguments.JobRef, 768)) {
			return p.readJenkins(ctx, def, operation, arguments.JobRef)
		}
	case Kubernetes:
		switch operation {
		case ListDeployments:
			if arguments == (ReadInput{}) {
				return p.listDeployments(ctx, def)
			}
		case ListPods:
			if arguments == (ReadInput{}) {
				return p.listPods(ctx, def)
			}
		case GetEvents:
			if arguments == (ReadInput{}) {
				return p.getEvents(ctx, def)
			}
		case GetPodLogs:
			if arguments == (ReadInput{Pod: arguments.Pod, Container: arguments.Container, TailLines: arguments.TailLines}) && arguments.Pod != "" {
				return p.getPodLogs(ctx, def, arguments.Pod, arguments.Container, arguments.TailLines)
			}
		}
	}
	return nil, ErrInput
}

// JenkinsForBuild gives the controlled executor access to a build-enabled
// connector. The caller still has to authorize and approve the action.
func (p *Providers) JenkinsForBuild(def Definition) (*jenkins.Client, error) {
	if p == nil || p.policy == nil {
		return nil, ErrUnavailable
	}
	prov, ok := p.Registry().Get(def.Type)
	if !ok {
		return nil, ErrDenied
	}
	bp, ok := prov.(JenkinsBuildProvider)
	if !ok {
		return nil, ErrDenied
	}
	return bp.JenkinsForBuild(p.policy, def)
}

func (p *Providers) jenkinsClient(def Definition) (*jenkins.Client, error) {
	if p == nil || p.policy == nil {
		return nil, ErrUnavailable
	}
	base, host, err := httpEndpoint(def.Config.BaseURL)
	if err != nil {
		return nil, err
	}
	clientTLS, err := p.tlsConfig(host, def.Config)
	if err != nil {
		return nil, err
	}
	if def.Config.Folder == "" {
		return nil, ErrInput
	}
	folder := def.Config.Folder
	if folder == "/" {
		folder = ""
	}
	client, err := jenkins.New(jenkins.Config{
		ControllerID: def.ID, OrgID: def.OrgID, BaseURL: base.String(),
		Username: def.Credentials.Username, APIToken: def.Credentials.Secret, Folders: []string{folder},
	}, p.policy.DialContext, clientTLS)
	if err != nil {
		return nil, ErrInput
	}
	return client, nil
}

func (p *Providers) readJenkins(ctx context.Context, def Definition, operation, jobRef string) (any, error) {
	client, err := p.jenkinsClient(def)
	if err != nil {
		return nil, err
	}
	if operation == ListJobs {
		jobs, err := client.ListJobs(ctx)
		if err != nil {
			return nil, jenkinsReadError(err)
		}
		result := make([]JenkinsJob, len(jobs))
		for i, job := range jobs {
			result[i] = JenkinsJob(job)
		}
		return ListJobsResult{Jobs: result}, nil
	}
	job, err := client.DescribeJob(ctx, jobRef)
	if err != nil {
		return nil, jenkinsReadError(err)
	}
	result := DescribeJobResult{
		JenkinsJob: JenkinsJob(job.Job), SchemaRevision: job.SchemaRevision,
		CanSubmit: def.Config.AllowBuilds && job.CanSubmit,
	}
	if job.Parameters != nil {
		result.Parameters = make([]JenkinsParameter, len(job.Parameters))
		for i, parameter := range job.Parameters {
			result.Parameters[i] = JenkinsParameter(parameter)
		}
	}
	return result, nil
}

func jenkinsReadError(err error) error {
	switch {
	case errors.Is(err, jenkins.ErrInput):
		return ErrInput
	case errors.Is(err, jenkins.ErrDenied):
		return ErrDenied
	default:
		return ErrUnavailable
	}
}

// RestartKubernetesDeployment executes a controlled rollout restart on a
// restart-enabled Kubernetes connector. The caller must authorize and approve
// the action before invoking this method.
func (p *Providers) RestartKubernetesDeployment(ctx context.Context, def Definition, deployment string) (RolloutRestartResult, error) {
	if p == nil || p.policy == nil {
		return RolloutRestartResult{}, ErrUnavailable
	}
	prov, ok := p.Registry().Get(def.Type)
	if !ok {
		return RolloutRestartResult{}, ErrDenied
	}
	rp, ok := prov.(KubernetesRolloutProvider)
	if !ok {
		return RolloutRestartResult{}, ErrDenied
	}
	ctx, cancel := context.WithTimeout(ctx, providerDeadline)
	defer cancel()
	release, err := p.governor.Acquire(ctx, def.ID, def.Revision)
	if err != nil {
		return RolloutRestartResult{}, err
	}
	out, err := rp.RestartDeployment(withGovernor(ctx, p.governor), p.policy, def, deployment)
	release(err)
	return out, err
}
