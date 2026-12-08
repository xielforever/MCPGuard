package connectors

import (
	"encoding/json"
	"errors"
	"time"

	connector "github.com/xielforever/MCPGuard/pkg/connectors"
)

var (
	ErrInput       = connector.ErrInput
	ErrDenied      = connector.ErrDenied
	ErrConflict    = errors.New("connector configuration conflict")
	ErrNotFound    = errors.New("connector not found")
	ErrUnavailable = connector.ErrUnavailable
)

type CreateInput struct {
	Name         string                `json:"name"`
	Type         connector.Kind        `json:"type"`
	Config       connector.Config      `json:"config"`
	RawConfig    json.RawMessage       `json:"-"`
	Credentials  connector.Credentials `json:"credentials"`
	PrincipalIDs []string              `json:"principalIds"`
	GroupIDs     []string              `json:"groupIds,omitempty"`
}

type UpdateInput struct {
	Config      connector.Config       `json:"config"`
	RawConfig   json.RawMessage        `json:"-"`
	Credentials *connector.Credentials `json:"credentials,omitempty"`
}

type GrantsInput struct {
	PrincipalIDs []string `json:"principalIds"`
	GroupIDs     []string `json:"groupIds,omitempty"`
}

type Summary struct {
	ID         string         `json:"id"`
	Name       string         `json:"name"`
	Type       connector.Kind `json:"type"`
	Revision   int64          `json:"revision"`
	Enabled    bool           `json:"enabled"`
	TestStatus string         `json:"testStatus"`
	ProbeCode  string         `json:"probeCode,omitempty"`
	TestedAt   *time.Time     `json:"testedAt,omitempty"`
	ArchivedAt *time.Time     `json:"archivedAt,omitempty"`
}

// Detail is the admin-only view of a connector including its non-secret config
// and current principal/group grants. Credentials are never included.
type Detail struct {
	Summary
	Config       json.RawMessage `json:"config"`
	PrincipalIDs []string        `json:"principalIds"`
	GroupIDs     []string        `json:"groupIds,omitempty"`
}

type Event struct {
	Type       string    `json:"type"`
	Revision   int64     `json:"revision"`
	ActorID    string    `json:"actorId"`
	DetailCode string    `json:"detailCode,omitempty"`
	At         time.Time `json:"at"`
}
