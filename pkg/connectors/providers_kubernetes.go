package connectors

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

const (
	maxDeployments = 100
	maxPods        = 100
	maxEvents      = 50
	maxK8sResponse = 1 << 20
	maxPodLogBytes = 32 << 10
	maxPodLogLines = 200
)

func (p *Providers) k8sHTTPGet(ctx context.Context, def Definition, pathSuffix, rawQuery string, maxBytes int64) ([]byte, error) {
	config := def.Config
	base, host, err := httpEndpoint(config.BaseURL)
	if err != nil {
		return nil, err
	}
	if !dnsLabel.MatchString(config.Namespace) {
		return nil, ErrInput
	}
	clientTLS, err := p.tlsConfig(host, config)
	if err != nil {
		return nil, err
	}
	base.Path += pathSuffix
	base.RawQuery = rawQuery
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, base.String(), nil)
	if err != nil {
		return nil, ErrInput
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Authorization", "Bearer "+def.Credentials.Secret)
	tr, err := p.acquireK8sTransport(def, clientTLS)
	if err != nil {
		return nil, err
	}
	client := &http.Client{
		Timeout: providerDeadline,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
		Transport: tr,
	}
	response, err := client.Do(request)
	if err != nil {
		if isEgressErr(err) {
			return nil, ErrEgressDenied
		}
		return nil, ErrUnavailable
	}
	defer response.Body.Close()
	switch response.StatusCode {
	case http.StatusUnauthorized:
		return nil, ErrAuthFailed
	case http.StatusForbidden, http.StatusNotFound:
		return nil, ErrDenied
	case http.StatusOK:
	default:
		return nil, ErrUnavailable
	}
	raw, err := io.ReadAll(io.LimitReader(response.Body, maxBytes+1))
	if err != nil || int64(len(raw)) > maxBytes {
		return nil, ErrUnavailable
	}
	return raw, nil
}

func isEgressErr(err error) bool {
	if err == nil {
		return false
	}
	var urlErr *url.Error
	if err == ErrEgressDenied {
		return true
	}
	if ue, ok := err.(*url.Error); ok {
		urlErr = ue
		return urlErr.Err == ErrEgressDenied
	}
	return false
}

func (p *Providers) listDeployments(ctx context.Context, def Definition) (any, error) {
	config := def.Config
	raw, err := p.k8sHTTPGet(ctx, def, "/apis/apps/v1/namespaces/"+config.Namespace+"/deployments", "limit=100", maxK8sResponse)
	if err != nil {
		return nil, err
	}
	var list struct {
		APIVersion string `json:"apiVersion"`
		Kind       string `json:"kind"`
		Metadata   struct {
			Continue string `json:"continue"`
		} `json:"metadata"`
		Items []struct {
			Metadata struct {
				Name      string `json:"name"`
				Namespace string `json:"namespace"`
			} `json:"metadata"`
			Spec struct {
				Replicas int32 `json:"replicas"`
			} `json:"spec"`
			Status struct {
				ReadyReplicas     int32 `json:"readyReplicas"`
				AvailableReplicas int32 `json:"availableReplicas"`
			} `json:"status"`
		} `json:"items"`
	}
	if json.Unmarshal(raw, &list) != nil || list.APIVersion != "apps/v1" || list.Kind != "DeploymentList" ||
		list.Items == nil || len(list.Items) > maxDeployments {
		return nil, ErrUnavailable
	}
	deployments := make([]KubernetesDeployment, 0, len(list.Items))
	for _, item := range list.Items {
		if item.Metadata.Namespace != config.Namespace || !dnsName(item.Metadata.Name) ||
			item.Spec.Replicas < 0 || item.Status.ReadyReplicas < 0 || item.Status.AvailableReplicas < 0 {
			return nil, ErrUnavailable
		}
		deployments = append(deployments, KubernetesDeployment{
			Name: item.Metadata.Name, DesiredReplicas: item.Spec.Replicas,
			ReadyReplicas: item.Status.ReadyReplicas, AvailableReplicas: item.Status.AvailableReplicas,
		})
	}
	return ListDeploymentsResult{
		Namespace: config.Namespace, Deployments: deployments, Truncated: list.Metadata.Continue != "",
	}, nil
}

func (p *Providers) listPods(ctx context.Context, def Definition) (any, error) {
	config := def.Config
	raw, err := p.k8sHTTPGet(ctx, def, "/api/v1/namespaces/"+config.Namespace+"/pods", "limit=100", maxK8sResponse)
	if err != nil {
		return nil, err
	}
	var list struct {
		APIVersion string `json:"apiVersion"`
		Kind       string `json:"kind"`
		Metadata   struct {
			Continue string `json:"continue"`
		} `json:"metadata"`
		Items []struct {
			Metadata struct {
				Name      string `json:"name"`
				Namespace string `json:"namespace"`
			} `json:"metadata"`
			Spec struct {
				NodeName string `json:"nodeName"`
			} `json:"spec"`
			Status struct {
				Phase             string `json:"phase"`
				ContainerStatuses []struct {
					Ready        bool  `json:"ready"`
					RestartCount int32 `json:"restartCount"`
				} `json:"containerStatuses"`
			} `json:"status"`
		} `json:"items"`
	}
	if json.Unmarshal(raw, &list) != nil || list.APIVersion != "v1" || list.Kind != "PodList" ||
		list.Items == nil || len(list.Items) > maxPods {
		return nil, ErrUnavailable
	}
	pods := make([]KubernetesPod, 0, len(list.Items))
	for _, item := range list.Items {
		if item.Metadata.Namespace != config.Namespace || !dnsName(item.Metadata.Name) {
			return nil, ErrUnavailable
		}
		ready := len(item.Status.ContainerStatuses) > 0
		var restarts int32
		for _, cs := range item.Status.ContainerStatuses {
			if !cs.Ready {
				ready = false
			}
			restarts += cs.RestartCount
		}
		pods = append(pods, KubernetesPod{
			Name:     item.Metadata.Name,
			Phase:    item.Status.Phase,
			Ready:    ready,
			Restarts: restarts,
			NodeName: item.Spec.NodeName,
		})
	}
	return ListPodsResult{
		Namespace: config.Namespace, Pods: pods, Truncated: list.Metadata.Continue != "",
	}, nil
}

func (p *Providers) getEvents(ctx context.Context, def Definition) (any, error) {
	config := def.Config
	raw, err := p.k8sHTTPGet(ctx, def, "/api/v1/namespaces/"+config.Namespace+"/events", fmt.Sprintf("limit=%d", maxEvents), maxK8sResponse)
	if err != nil {
		return nil, err
	}
	var list struct {
		APIVersion string `json:"apiVersion"`
		Kind       string `json:"kind"`
		Metadata   struct {
			Continue string `json:"continue"`
		} `json:"metadata"`
		Items []struct {
			Metadata struct {
				Name      string `json:"name"`
				Namespace string `json:"namespace"`
			} `json:"metadata"`
			Type           string `json:"type"`
			Reason         string `json:"reason"`
			Message        string `json:"message"`
			Count          int32  `json:"count"`
			InvolvedObject struct {
				Kind string `json:"kind"`
				Name string `json:"name"`
			} `json:"involvedObject"`
		} `json:"items"`
	}
	if json.Unmarshal(raw, &list) != nil || list.APIVersion != "v1" || list.Kind != "EventList" ||
		list.Items == nil || len(list.Items) > maxEvents {
		return nil, ErrUnavailable
	}
	events := make([]KubernetesEvent, 0, len(list.Items))
	for _, item := range list.Items {
		if item.Metadata.Namespace != config.Namespace {
			return nil, ErrUnavailable
		}
		msg := item.Message
		if len(msg) > 512 {
			msg = msg[:512]
		}
		events = append(events, KubernetesEvent{
			Name:         item.Metadata.Name,
			Type:         item.Type,
			Reason:       item.Reason,
			InvolvedKind: item.InvolvedObject.Kind,
			InvolvedName: item.InvolvedObject.Name,
			Count:        item.Count,
			Message:      msg,
		})
	}
	return GetEventsResult{
		Namespace: config.Namespace, Events: events, Truncated: list.Metadata.Continue != "",
	}, nil
}

func (p *Providers) getPodLogs(ctx context.Context, def Definition, pod, container string, tailLines int) (any, error) {
	if !dnsName(pod) {
		return nil, ErrInput
	}
	if container != "" && !dnsLabel.MatchString(container) {
		return nil, ErrInput
	}
	if tailLines <= 0 {
		tailLines = 50
	}
	if tailLines > maxPodLogLines {
		return nil, ErrInput
	}
	q := url.Values{}
	q.Set("tailLines", strconv.Itoa(tailLines))
	q.Set("limitBytes", strconv.Itoa(maxPodLogBytes))
	if container != "" {
		q.Set("container", container)
	}
	config := def.Config
	raw, err := p.k8sHTTPGet(ctx, def, "/api/v1/namespaces/"+config.Namespace+"/pods/"+pod+"/log", q.Encode(), maxPodLogBytes)
	if err != nil {
		return nil, err
	}
	return PodLogsResult{
		Namespace: config.Namespace,
		Pod:       pod,
		Container: container,
		Logs:      string(raw),
		Truncated: len(raw) >= maxPodLogBytes,
	}, nil
}

func (p *Providers) acquireK8sTransport(def Definition, clientTLS *tls.Config) (*http.Transport, error) {
	if p.governor != nil && def.ID != "" && def.Revision > 0 {
		res, err := p.governor.GetOrPutResource(def.ID, def.Revision, "k8s-http", func() (io.Closer, error) {
			return &closerHTTPTransport{transport: &http.Transport{
				DialContext:            p.policy.DialContext,
				TLSClientConfig:        clientTLS,
				MaxIdleConns:           4,
				MaxIdleConnsPerHost:    4,
				IdleConnTimeout:        30 * time.Second,
				MaxResponseHeaderBytes: 16 << 10,
			}}, nil
		})
		if err != nil {
			return nil, err
		}
		return res.(*closerHTTPTransport).transport, nil
	}
	return &http.Transport{
		DialContext:            p.policy.DialContext,
		TLSClientConfig:        clientTLS,
		DisableKeepAlives:      true,
		MaxResponseHeaderBytes: 16 << 10,
	}, nil
}

func (p *Providers) restartDeployment(ctx context.Context, def Definition, deployment string) (RolloutRestartResult, error) {
	if !dnsName(deployment) {
		return RolloutRestartResult{}, ErrInput
	}
	config := def.Config
	base, host, err := httpEndpoint(config.BaseURL)
	if err != nil {
		return RolloutRestartResult{}, err
	}
	if !dnsLabel.MatchString(config.Namespace) {
		return RolloutRestartResult{}, ErrInput
	}
	clientTLS, err := p.tlsConfig(host, config)
	if err != nil {
		return RolloutRestartResult{}, err
	}
	restartedAt := time.Now().UTC().Format(time.RFC3339)
	patchBody, _ := json.Marshal(map[string]any{
		"spec": map[string]any{
			"template": map[string]any{
				"metadata": map[string]any{
					"annotations": map[string]string{
						"kubectl.kubernetes.io/restartedAt": restartedAt,
					},
				},
			},
		},
	})
	base.Path += "/apis/apps/v1/namespaces/" + config.Namespace + "/deployments/" + deployment
	request, err := http.NewRequestWithContext(ctx, http.MethodPatch, base.String(), bytes.NewReader(patchBody))
	if err != nil {
		return RolloutRestartResult{}, ErrInput
	}
	request.Header.Set("Content-Type", "application/strategic-merge-patch+json")
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Authorization", "Bearer "+def.Credentials.Secret)
	tr, err := p.acquireK8sTransport(def, clientTLS)
	if err != nil {
		return RolloutRestartResult{}, err
	}
	client := &http.Client{
		Timeout: providerDeadline,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
		Transport: tr,
	}
	response, err := client.Do(request)
	if err != nil {
		if isEgressErr(err) {
			return RolloutRestartResult{}, ErrEgressDenied
		}
		return RolloutRestartResult{}, ErrUnavailable
	}
	defer response.Body.Close()
	switch response.StatusCode {
	case http.StatusUnauthorized:
		return RolloutRestartResult{}, ErrAuthFailed
	case http.StatusForbidden, http.StatusNotFound:
		return RolloutRestartResult{}, ErrDenied
	case http.StatusOK:
		return RolloutRestartResult{
			Namespace:   config.Namespace,
			Deployment:  deployment,
			RestartedAt: restartedAt,
		}, nil
	default:
		return RolloutRestartResult{}, ErrUnavailable
	}
}
