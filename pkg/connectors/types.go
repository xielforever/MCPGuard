package connectors

import (
	"encoding/json"
	"errors"
	"fmt"
)

// MaxRedisKeyBytes is the connector's limit for both probes and reads.
const MaxRedisKeyBytes = 1024

// MaxMySQLIdentifierBytes is the maximum UTF-8 size of a 64-character identifier.
const MaxMySQLIdentifierBytes = 256

// Kind identifies a supported backend.
type Kind string

const (
	PostgreSQL Kind = "postgresql"
	MySQL      Kind = "mysql"
	Redis      Kind = "redis"
	Jenkins    Kind = "jenkins"
	Kubernetes Kind = "kubernetes"
)

const (
	ListTables      = "list_tables"
	ListColumns     = "list_columns"
	ReadOnlyQuery   = "query"
	GetKey          = "get"
	ScanKeys        = "scan_keys"
	KeyType         = "type"
	KeyTTL          = "ttl"
	ListJobs        = "list_jobs"
	DescribeJob     = "describe_job"
	ListDeployments = "list_deployments"
	ListPods        = "list_pods"
	GetEvents       = "get_events"
	GetPodLogs      = "get_pod_logs"
)

var (
	ErrInput        = errors.New("invalid connector input")
	ErrDenied       = errors.New("connector access denied")
	ErrUnavailable  = errors.New("connector unavailable")
	ErrEgressDenied = fmt.Errorf("%w: destination outside allowed egress policy", ErrDenied)
	ErrAuthFailed   = fmt.Errorf("%w: backend authentication failed", ErrDenied)
	ErrTLSError     = fmt.Errorf("%w: tls handshake or certificate verification failed", ErrUnavailable)
)

// Config contains the endpoint, resource scope and capabilities for built-in backends.
type Config struct {
	Host          string `json:"host,omitempty"`
	Port          int    `json:"port,omitempty"`
	TLS           bool   `json:"tls,omitempty"`
	CACertificate string `json:"caCertificate,omitempty"`
	Database      string `json:"database,omitempty"`
	Schema        string `json:"schema,omitempty"`
	KeyPrefix     string `json:"keyPrefix,omitempty"`
	ProbeKey      string `json:"probeKey,omitempty"`
	BaseURL       string `json:"baseUrl,omitempty"`
	Folder        string `json:"folder,omitempty"`
	AllowBuilds   bool   `json:"allowBuilds,omitempty"`
	AllowRestarts bool   `json:"allowRestarts,omitempty"`
	Namespace     string `json:"namespace,omitempty"`
}

// Credentials holds private backend authentication material.
type Credentials struct {
	Username string `json:"username,omitempty"`
	Secret   string `json:"secret"`
}

// Definition is an authorized connection binding from the host application.
// A Jenkins binding requires a stable connector ID and organization UUID
// to keep job references unique to that endpoint and its authorized scope.
// JSON representations omit configuration and credentials.
type Definition struct {
	ID          string
	OrgID       string
	Type        Kind
	Revision    int64           `json:"-"`
	Config      Config          `json:"-"`
	RawConfig   json.RawMessage `json:"-"`
	Credentials Credentials     `json:"-"`
}

// ReadInput carries operation-specific selectors.
type ReadInput struct {
	Key       string `json:"key,omitempty"`
	JobRef    string `json:"jobRef,omitempty"`
	Table     string `json:"table,omitempty"`
	SQL       string `json:"sql,omitempty"`
	Limit     int    `json:"limit,omitempty"`
	Pattern   string `json:"pattern,omitempty"`
	Count     int    `json:"count,omitempty"`
	Pod       string `json:"pod,omitempty"`
	Container string `json:"container,omitempty"`
	TailLines int    `json:"tailLines,omitempty"`
}

type ListTablesResult struct {
	Schema    string   `json:"schema"`
	Tables    []string `json:"tables"`
	Truncated bool     `json:"truncated"`
}

type PGColumnsResult struct {
	Schema    string     `json:"schema"`
	Table     string     `json:"table"`
	Columns   []PGColumn `json:"columns"`
	Truncated bool       `json:"truncated"`
}

type PGColumn struct {
	Name            string `json:"name"`
	DataType        string `json:"dataType"`
	Nullable        bool   `json:"nullable"`
	OrdinalPosition int    `json:"ordinalPosition"`
}

type QueryResult struct {
	Columns   []string `json:"columns"`
	Rows      [][]any  `json:"rows"`
	Truncated bool     `json:"truncated"`
}

type MySQLTablesResult struct {
	Database  string   `json:"database"`
	Tables    []string `json:"tables"`
	Truncated bool     `json:"truncated"`
}

type MySQLColumnsResult struct {
	Database  string        `json:"database"`
	Table     string        `json:"table"`
	Columns   []MySQLColumn `json:"columns"`
	Truncated bool          `json:"truncated"`
}

type MySQLColumn struct {
	Name            string `json:"name"`
	DataType        string `json:"dataType"`
	Nullable        bool   `json:"nullable"`
	OrdinalPosition int    `json:"ordinalPosition"`
}

type GetKeyResult struct {
	Key      string  `json:"key"`
	Found    bool    `json:"found"`
	Value    *string `json:"value,omitempty"`
	Encoding string  `json:"encoding,omitempty"`
}

type ScanKeysResult struct {
	Prefix    string   `json:"prefix"`
	Keys      []string `json:"keys"`
	Truncated bool     `json:"truncated"`
}

type KeyTypeResult struct {
	Key  string `json:"key"`
	Type string `json:"type"`
}

type KeyTTLResult struct {
	Key        string `json:"key"`
	TTLSeconds int64  `json:"ttlSeconds"`
}

type ListJobsResult struct {
	Jobs []JenkinsJob `json:"jobs"`
}

type JenkinsJob struct {
	JobRef    string `json:"jobRef"`
	FullName  string `json:"fullName"`
	Name      string `json:"name"`
	Buildable bool   `json:"buildable"`
}

type JenkinsParameter struct {
	Name         string   `json:"name"`
	Type         string   `json:"type"`
	Description  string   `json:"description,omitempty"`
	Choices      []string `json:"choices,omitempty"`
	HasDefault   bool     `json:"hasDefault"`
	DefaultValue any      `json:"defaultValue,omitempty"`
	Required     bool     `json:"required"`
}

type DescribeJobResult struct {
	JenkinsJob
	Parameters     []JenkinsParameter `json:"parameters"`
	SchemaRevision string             `json:"schemaRevision"`
	CanSubmit      bool               `json:"canSubmit"`
}

type ListDeploymentsResult struct {
	Namespace   string                 `json:"namespace"`
	Deployments []KubernetesDeployment `json:"deployments"`
	Truncated   bool                   `json:"truncated"`
}

type KubernetesDeployment struct {
	Name              string `json:"name"`
	DesiredReplicas   int32  `json:"desiredReplicas"`
	ReadyReplicas     int32  `json:"readyReplicas"`
	AvailableReplicas int32  `json:"availableReplicas"`
}

type ListPodsResult struct {
	Namespace string          `json:"namespace"`
	Pods      []KubernetesPod `json:"pods"`
	Truncated bool            `json:"truncated"`
}

type KubernetesPod struct {
	Name     string `json:"name"`
	Phase    string `json:"phase"`
	Ready    bool   `json:"ready"`
	Restarts int32  `json:"restarts"`
	NodeName string `json:"nodeName,omitempty"`
}

type GetEventsResult struct {
	Namespace string            `json:"namespace"`
	Events    []KubernetesEvent `json:"events"`
	Truncated bool              `json:"truncated"`
}

type KubernetesEvent struct {
	Name         string `json:"name"`
	Type         string `json:"type"`
	Reason       string `json:"reason"`
	InvolvedKind string `json:"involvedKind"`
	InvolvedName string `json:"involvedName"`
	Count        int32  `json:"count"`
	Message      string `json:"message"`
}

type PodLogsResult struct {
	Namespace string `json:"namespace"`
	Pod       string `json:"pod"`
	Container string `json:"container,omitempty"`
	Logs      string `json:"logs"`
	Truncated bool   `json:"truncated"`
}

type RolloutRestartResult struct {
	Namespace   string `json:"namespace"`
	Deployment  string `json:"deployment"`
	RestartedAt string `json:"restartedAt"`
}
