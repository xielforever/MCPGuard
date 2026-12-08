package connectors

import (
	"bytes"
	"context"
	"encoding/json"
	"io"

	"github.com/xielforever/MCPGuard/internal/jenkins"
)

func decodeStrictJSON(raw json.RawMessage, dst any) error {
	if len(raw) == 0 {
		raw = json.RawMessage(`{}`)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return ErrInput
	}
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		return ErrInput
	}
	return nil
}

func decodeDefinitionConfig(def Definition) (Config, error) {
	if len(def.RawConfig) == 0 {
		return def.Config, nil
	}
	var cfg Config
	if err := json.Unmarshal(def.RawConfig, &cfg); err != nil {
		return Config{}, ErrInput
	}
	return cfg, nil
}

func validateBuiltin(ctx context.Context, egress *EgressPolicy, kind Kind, rawConfig json.RawMessage, creds Credentials) (json.RawMessage, error) {
	var cfg Config
	if err := decodeStrictJSON(rawConfig, &cfg); err != nil {
		return nil, ErrInput
	}
	p := &Providers{policy: egress, governor: governorFromContext(ctx)}
	normalized, err := p.validateBuiltinConfig(ctx, kind, cfg, creds)
	if err != nil {
		return nil, err
	}
	return json.Marshal(normalized)
}

func decodeReadInput(raw json.RawMessage) (ReadInput, error) {
	var in ReadInput
	if len(raw) == 0 {
		return in, nil
	}
	if err := decodeStrictJSON(raw, &in); err != nil {
		return ReadInput{}, ErrInput
	}
	return in, nil
}

// --- PostgreSQL Provider ---

type postgresProvider struct{}

func (postgresProvider) Kind() Kind { return PostgreSQL }

func (postgresProvider) Descriptor() ProviderDescriptor {
	return ProviderDescriptor{
		Kind:        PostgreSQL,
		Label:       "PostgreSQL",
		DefaultPort: 5432,
		ConfigFields: []FieldSpec{
			{Key: "host", Label: "主机", Type: "text", Required: true, MaxLength: 253},
			{Key: "port", Label: "端口", Type: "number", Required: true, Default: 5432, Min: intPtr(1), Max: intPtr(65535)},
			{Key: "tls", Label: "使用 TLS", Type: "boolean", Default: true},
			{Key: "database", Label: "数据库", Type: "text", Required: true, MaxLength: 63},
			{Key: "schema", Label: "Schema", Type: "text", Required: true, MaxLength: 63},
			{Key: "caCertificate", Label: "CA 证书（可选）", Type: "textarea", MaxLength: 16384, Hint: "仅在使用私有 CA 时填写 PEM 证书。"},
		},
		CredentialFields: []FieldSpec{
			{Key: "username", Label: "服务账号", Type: "text", Required: true, MaxLength: 256},
			{Key: "secret", Label: "密码", Type: "password", Required: true, MaxLength: 8192, Secret: true},
		},
		Tools: []ToolSpec{
			{
				Name:        "connector.pg.list_tables",
				Description: "List accessible tables in a PostgreSQL connector's configured schema.",
				Operation:   ListTables,
				ReadOnly:    true,
			},
			{
				Name:        "connector.pg.list_columns",
				Description: "List columns of one accessible table in a PostgreSQL connector's configured schema.",
				Operation:   ListColumns,
				ReadOnly:    true,
				Args: []ToolArgSpec{
					{Name: "table", Type: "string", Required: true, MinLength: 1, MaxLength: 63},
				},
			},
			{
				Name:        "connector.pg.query",
				Description: "Run a bounded single-statement read-only SELECT query in the configured PostgreSQL schema.",
				Operation:   ReadOnlyQuery,
				ReadOnly:    true,
				Args: []ToolArgSpec{
					{Name: "sql", Type: "string", Required: true, MinLength: 1, MaxLength: MaxReadOnlySQLBytes},
					{Name: "limit", Type: "integer", Required: false, Minimum: intPtr(1), Maximum: intPtr(MaxReadOnlyQueryRows)},
				},
			},
		},
	}
}

func (postgresProvider) Validate(ctx context.Context, egress *EgressPolicy, rawConfig json.RawMessage, creds Credentials) (json.RawMessage, error) {
	return validateBuiltin(ctx, egress, PostgreSQL, rawConfig, creds)
}

func (postgresProvider) Probe(ctx context.Context, egress *EgressPolicy, def Definition) ProbeResult {
	_, err := (postgresProvider{}).Execute(ctx, egress, def, ListTables, nil)
	return ProbeResult{OK: err == nil, Code: classifyProbeError(ctx, err)}
}

func (postgresProvider) Execute(ctx context.Context, egress *EgressPolicy, def Definition, operation string, rawArgs json.RawMessage) (any, error) {
	cfg, err := decodeDefinitionConfig(def)
	if err != nil {
		return nil, err
	}
	in, err := decodeReadInput(rawArgs)
	if err != nil {
		return nil, err
	}
	def.Config = cfg
	p := &Providers{policy: egress, governor: governorFromContext(ctx)}
	return p.readBuiltin(ctx, def, operation, in)
}

// --- MySQL Provider ---

type mysqlProvider struct{}

func (mysqlProvider) Kind() Kind { return MySQL }

func (mysqlProvider) Descriptor() ProviderDescriptor {
	return ProviderDescriptor{
		Kind:        MySQL,
		Label:       "MySQL",
		DefaultPort: 3306,
		ConfigFields: []FieldSpec{
			{Key: "host", Label: "主机", Type: "text", Required: true, MaxLength: 253},
			{Key: "port", Label: "端口", Type: "number", Required: true, Default: 3306, Min: intPtr(1), Max: intPtr(65535)},
			{Key: "tls", Label: "使用 TLS", Type: "boolean", Default: true},
			{Key: "database", Label: "数据库", Type: "text", Required: true, MaxLength: 64, Hint: "只开放该数据库的表目录、字段结构与受限只读查询。"},
			{Key: "caCertificate", Label: "CA 证书（可选）", Type: "textarea", MaxLength: 16384, Hint: "仅在使用私有 CA 时填写 PEM 证书。"},
		},
		CredentialFields: []FieldSpec{
			{Key: "username", Label: "服务账号", Type: "text", Required: true, MaxLength: 256},
			{Key: "secret", Label: "密码", Type: "password", Required: true, MaxLength: 8192, Secret: true},
		},
		Tools: []ToolSpec{
			{
				Name:        "connector.mysql.list_tables",
				Description: "List accessible base tables in the MySQL App's configured database.",
				Operation:   ListTables,
				ReadOnly:    true,
			},
			{
				Name:        "connector.mysql.list_columns",
				Description: "List fields of one table in the MySQL App's configured database. Use the unqualified table name from list_tables.",
				Operation:   ListColumns,
				ReadOnly:    true,
				Args: []ToolArgSpec{
					{Name: "table", Type: "string", Required: true, MinLength: 1, MaxLength: MaxMySQLIdentifierBytes},
				},
			},
			{
				Name:        "connector.mysql.query",
				Description: "Run a bounded single-statement read-only SELECT query in the configured MySQL database.",
				Operation:   ReadOnlyQuery,
				ReadOnly:    true,
				Args: []ToolArgSpec{
					{Name: "sql", Type: "string", Required: true, MinLength: 1, MaxLength: MaxReadOnlySQLBytes},
					{Name: "limit", Type: "integer", Required: false, Minimum: intPtr(1), Maximum: intPtr(MaxReadOnlyQueryRows)},
				},
			},
		},
	}
}

func (mysqlProvider) Validate(ctx context.Context, egress *EgressPolicy, rawConfig json.RawMessage, creds Credentials) (json.RawMessage, error) {
	return validateBuiltin(ctx, egress, MySQL, rawConfig, creds)
}

func (mysqlProvider) Probe(ctx context.Context, egress *EgressPolicy, def Definition) ProbeResult {
	_, err := (mysqlProvider{}).Execute(ctx, egress, def, ListTables, nil)
	return ProbeResult{OK: err == nil, Code: classifyProbeError(ctx, err)}
}

func (mysqlProvider) Execute(ctx context.Context, egress *EgressPolicy, def Definition, operation string, rawArgs json.RawMessage) (any, error) {
	cfg, err := decodeDefinitionConfig(def)
	if err != nil {
		return nil, err
	}
	in, err := decodeReadInput(rawArgs)
	if err != nil {
		return nil, err
	}
	def.Config = cfg
	p := &Providers{policy: egress, governor: governorFromContext(ctx)}
	return p.readBuiltin(ctx, def, operation, in)
}

// --- Redis Provider ---

type redisProvider struct{}

func (redisProvider) Kind() Kind { return Redis }

func (redisProvider) Descriptor() ProviderDescriptor {
	return ProviderDescriptor{
		Kind:        Redis,
		Label:       "Redis",
		DefaultPort: 6379,
		ConfigFields: []FieldSpec{
			{Key: "host", Label: "主机", Type: "text", Required: true, MaxLength: 253},
			{Key: "port", Label: "端口", Type: "number", Required: true, Default: 6379, Min: intPtr(1), Max: intPtr(65535)},
			{Key: "tls", Label: "使用 TLS", Type: "boolean", Default: true},
			{Key: "keyPrefix", Label: "允许的键前缀", Type: "text", Required: true, MaxLength: 256},
			{Key: "probeKey", Label: "用于测试的键", Type: "text", Required: true, MaxLength: MaxRedisKeyBytes, Hint: "使用已存在且符合允许前缀的键。"},
			{Key: "caCertificate", Label: "CA 证书（可选）", Type: "textarea", MaxLength: 16384, Hint: "仅在使用私有 CA 时填写 PEM 证书。"},
		},
		CredentialFields: []FieldSpec{
			{Key: "username", Label: "服务账号（Redis 6+ ACL，5.x 可留空）", Type: "text", Required: false, MaxLength: 256},
			{Key: "secret", Label: "密码", Type: "password", Required: true, MaxLength: 8192, Secret: true},
		},
		Tools: []ToolSpec{
			{
				Name:        "connector.redis.get",
				Description: "Get a key within a Redis connector's configured key prefix.",
				Operation:   GetKey,
				ReadOnly:    true,
				Args: []ToolArgSpec{
					{Name: "key", Type: "string", Required: true, MinLength: 1, MaxLength: MaxRedisKeyBytes},
				},
			},
			{
				Name:        "connector.redis.scan_keys",
				Description: "Scan keys matching a pattern within the Redis connector's configured key prefix.",
				Operation:   ScanKeys,
				ReadOnly:    true,
				Args: []ToolArgSpec{
					{Name: "pattern", Type: "string", Required: false, MinLength: 1, MaxLength: MaxRedisKeyBytes},
					{Name: "count", Type: "integer", Required: false, Minimum: intPtr(1), Maximum: intPtr(maxRedisScanKeys)},
				},
			},
			{
				Name:        "connector.redis.type",
				Description: "Read the Redis data type of a key within the configured key prefix.",
				Operation:   KeyType,
				ReadOnly:    true,
				Args: []ToolArgSpec{
					{Name: "key", Type: "string", Required: true, MinLength: 1, MaxLength: MaxRedisKeyBytes},
				},
			},
			{
				Name:        "connector.redis.ttl",
				Description: "Read the remaining TTL in seconds of a key within the configured key prefix.",
				Operation:   KeyTTL,
				ReadOnly:    true,
				Args: []ToolArgSpec{
					{Name: "key", Type: "string", Required: true, MinLength: 1, MaxLength: MaxRedisKeyBytes},
				},
			},
		},
	}
}

func (redisProvider) Validate(ctx context.Context, egress *EgressPolicy, rawConfig json.RawMessage, creds Credentials) (json.RawMessage, error) {
	return validateBuiltin(ctx, egress, Redis, rawConfig, creds)
}

func (redisProvider) Probe(ctx context.Context, egress *EgressPolicy, def Definition) ProbeResult {
	cfg, err := decodeDefinitionConfig(def)
	if err != nil {
		return ProbeResult{OK: false, Code: ProbeInvalidInput}
	}
	args, _ := json.Marshal(ReadInput{Key: cfg.ProbeKey})
	_, err = (redisProvider{}).Execute(ctx, egress, def, GetKey, args)
	return ProbeResult{OK: err == nil, Code: classifyProbeError(ctx, err)}
}

func (redisProvider) Execute(ctx context.Context, egress *EgressPolicy, def Definition, operation string, rawArgs json.RawMessage) (any, error) {
	cfg, err := decodeDefinitionConfig(def)
	if err != nil {
		return nil, err
	}
	in, err := decodeReadInput(rawArgs)
	if err != nil {
		return nil, err
	}
	def.Config = cfg
	p := &Providers{policy: egress, governor: governorFromContext(ctx)}
	return p.readBuiltin(ctx, def, operation, in)
}

// --- Jenkins Provider ---

type jenkinsProvider struct{}

func (jenkinsProvider) Kind() Kind { return Jenkins }

func (jenkinsProvider) Descriptor() ProviderDescriptor {
	return ProviderDescriptor{
		Kind:           Jenkins,
		Label:          "Jenkins",
		SupportsBuilds: true,
		ConfigFields: []FieldSpec{
			{Key: "baseUrl", Label: "服务地址", Type: "url", Required: true, MaxLength: 2048},
			{Key: "folder", Label: "任务目录", Type: "text", Required: true, Default: "/", MaxLength: 512, Hint: "使用 / 表示根目录。"},
			{Key: "allowBuilds", Label: "允许提交构建审批", Type: "boolean", Default: false, Hint: "仅具备受控构建权限的 MCP 用户可提交，构建仍需由独立审批人批准。"},
			{Key: "caCertificate", Label: "CA 证书（可选）", Type: "textarea", MaxLength: 16384, Hint: "仅在使用私有 CA 时填写 PEM 证书。"},
		},
		CredentialFields: []FieldSpec{
			{Key: "username", Label: "服务账号", Type: "text", Required: true, MaxLength: 256},
			{Key: "secret", Label: "API Token", Type: "password", Required: true, MaxLength: 1024, Secret: true},
		},
		Tools: []ToolSpec{
			{
				Name:        "connector.jenkins.list_jobs",
				Description: "List jobs in a Jenkins connector's configured folder.",
				Operation:   ListJobs,
				ReadOnly:    true,
			},
			{
				Name:        "connector.jenkins.describe_job",
				Description: "Read the current parameters of a job returned by connector.jenkins.list_jobs.",
				Operation:   DescribeJob,
				ReadOnly:    true,
				Args: []ToolArgSpec{
					{Name: "jobRef", Type: "string", Required: true, MinLength: 1, MaxLength: 2048},
				},
			},
		},
	}
}

func (jenkinsProvider) Validate(ctx context.Context, egress *EgressPolicy, rawConfig json.RawMessage, creds Credentials) (json.RawMessage, error) {
	return validateBuiltin(ctx, egress, Jenkins, rawConfig, creds)
}

func (jenkinsProvider) Probe(ctx context.Context, egress *EgressPolicy, def Definition) ProbeResult {
	_, err := (jenkinsProvider{}).Execute(ctx, egress, def, ListJobs, nil)
	return ProbeResult{OK: err == nil, Code: classifyProbeError(ctx, err)}
}

func (jenkinsProvider) Execute(ctx context.Context, egress *EgressPolicy, def Definition, operation string, rawArgs json.RawMessage) (any, error) {
	cfg, err := decodeDefinitionConfig(def)
	if err != nil {
		return nil, err
	}
	in, err := decodeReadInput(rawArgs)
	if err != nil {
		return nil, err
	}
	def.Config = cfg
	p := &Providers{policy: egress, governor: governorFromContext(ctx)}
	return p.readBuiltin(ctx, def, operation, in)
}

func (jenkinsProvider) JenkinsForBuild(egress *EgressPolicy, def Definition) (*jenkins.Client, error) {
	cfg, err := decodeDefinitionConfig(def)
	if err != nil {
		return nil, err
	}
	def.Config = cfg
	if def.Type != Jenkins || !def.Config.AllowBuilds {
		return nil, ErrDenied
	}
	p := &Providers{policy: egress}
	return p.jenkinsClient(def)
}

// --- Kubernetes Provider ---

type kubernetesProvider struct{}

func (kubernetesProvider) Kind() Kind { return Kubernetes }

func (kubernetesProvider) Descriptor() ProviderDescriptor {
	return ProviderDescriptor{
		Kind:             Kubernetes,
		Label:            "Kubernetes",
		SupportsRestarts: true,
		ConfigFields: []FieldSpec{
			{Key: "baseUrl", Label: "服务地址", Type: "url", Required: true, MaxLength: 2048},
			{Key: "namespace", Label: "授权命名空间", Type: "text", Required: true, MaxLength: 63},
			{Key: "allowRestarts", Label: "允许受控重启审批", Type: "boolean", Default: false, Hint: "仅具备审批授权的主体可触发 rollout restart。"},
			{Key: "caCertificate", Label: "CA 证书（可选）", Type: "textarea", MaxLength: 16384, Hint: "仅在使用私有 CA 时填写 PEM 证书。"},
		},
		CredentialFields: []FieldSpec{
			{Key: "secret", Label: "Bearer Token", Type: "password", Required: true, MaxLength: 8192, Secret: true},
		},
		Tools: []ToolSpec{
			{
				Name:        "connector.k8s.list_deployments",
				Description: "Read deployments in a Kubernetes connector's configured namespace.",
				Operation:   ListDeployments,
				ReadOnly:    true,
			},
			{
				Name:        "connector.k8s.list_pods",
				Description: "Read pods and container readiness/restart summary in the configured Kubernetes namespace.",
				Operation:   ListPods,
				ReadOnly:    true,
			},
			{
				Name:        "connector.k8s.get_events",
				Description: "Read recent events in the configured Kubernetes namespace.",
				Operation:   GetEvents,
				ReadOnly:    true,
			},
			{
				Name:        "connector.k8s.get_pod_logs",
				Description: "Read bounded tail logs of a pod in the configured Kubernetes namespace.",
				Operation:   GetPodLogs,
				ReadOnly:    true,
				Args: []ToolArgSpec{
					{Name: "pod", Type: "string", Required: true, MinLength: 1, MaxLength: 253},
					{Name: "container", Type: "string", Required: false, MinLength: 1, MaxLength: 63},
					{Name: "tailLines", Type: "integer", Required: false, Minimum: intPtr(1), Maximum: intPtr(maxPodLogLines)},
				},
			},
		},
	}
}

func (kubernetesProvider) Validate(ctx context.Context, egress *EgressPolicy, rawConfig json.RawMessage, creds Credentials) (json.RawMessage, error) {
	return validateBuiltin(ctx, egress, Kubernetes, rawConfig, creds)
}

func (kubernetesProvider) Probe(ctx context.Context, egress *EgressPolicy, def Definition) ProbeResult {
	_, err := (kubernetesProvider{}).Execute(ctx, egress, def, ListDeployments, nil)
	return ProbeResult{OK: err == nil, Code: classifyProbeError(ctx, err)}
}

func (kubernetesProvider) Execute(ctx context.Context, egress *EgressPolicy, def Definition, operation string, rawArgs json.RawMessage) (any, error) {
	cfg, err := decodeDefinitionConfig(def)
	if err != nil {
		return nil, err
	}
	in, err := decodeReadInput(rawArgs)
	if err != nil {
		return nil, err
	}
	def.Config = cfg
	p := &Providers{policy: egress, governor: governorFromContext(ctx)}
	return p.readBuiltin(ctx, def, operation, in)
}

func (kubernetesProvider) RestartDeployment(ctx context.Context, egress *EgressPolicy, def Definition, deployment string) (RolloutRestartResult, error) {
	cfg, err := decodeDefinitionConfig(def)
	if err != nil {
		return RolloutRestartResult{}, err
	}
	def.Config = cfg
	if def.Type != Kubernetes || !def.Config.AllowRestarts {
		return RolloutRestartResult{}, ErrDenied
	}
	p := &Providers{policy: egress, governor: governorFromContext(ctx)}
	return p.restartDeployment(ctx, def, deployment)
}
