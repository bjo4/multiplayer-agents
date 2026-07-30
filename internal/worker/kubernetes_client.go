package worker

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

// The Kubernetes API is plain REST over JSON and this runtime needs a very
// small slice of it: create, read, and delete Pods and Secrets. Talking to it
// directly keeps the platform's dependency surface as it is; client-go would
// replace six small direct dependencies with a tree of hundreds.

const serviceAccountDir = "/var/run/secrets/kubernetes.io/serviceaccount"

type kubeClient struct {
	baseURL   string
	token     string
	namespace string
	http      *http.Client
}

// KubernetesConfig locates and authenticates against the API server.
//
// An empty APIURL selects the in-cluster service account, which is the normal
// deployment. The explicit fields exist so a worker outside the cluster, or a
// test, can point at an API server without a kubeconfig parser.
type KubernetesConfig struct {
	APIURL    string
	Token     string
	CACert    []byte
	Namespace string
	// InsecureSkipVerify disables API server certificate verification. For
	// local testing only; it makes the connection trivially interceptable.
	InsecureSkipVerify bool
}

func newKubeClient(config KubernetesConfig) (*kubeClient, error) {
	baseURL := strings.TrimRight(config.APIURL, "/")
	token := config.Token
	namespace := config.Namespace
	caCert := config.CACert

	if baseURL == "" {
		// In-cluster: the API server address arrives as environment variables
		// and the credentials are projected into the pod.
		host, port := os.Getenv("KUBERNETES_SERVICE_HOST"), os.Getenv("KUBERNETES_SERVICE_PORT")
		if host == "" {
			return nil, errors.New("no Kubernetes API URL and no in-cluster service account")
		}
		if port == "" {
			port = "443"
		}
		baseURL = "https://" + net_JoinHostPort(host, port)
		if token == "" {
			raw, err := os.ReadFile(serviceAccountDir + "/token")
			if err != nil {
				return nil, fmt.Errorf("read service account token: %w", err)
			}
			token = strings.TrimSpace(string(raw))
		}
		if len(caCert) == 0 {
			caCert, _ = os.ReadFile(serviceAccountDir + "/ca.crt")
		}
		if namespace == "" {
			if raw, err := os.ReadFile(serviceAccountDir + "/namespace"); err == nil {
				namespace = strings.TrimSpace(string(raw))
			}
		}
	}
	if namespace == "" {
		namespace = "agent-platform-runtime"
	}

	transport := &http.Transport{}
	if len(caCert) > 0 {
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(caCert) {
			return nil, errors.New("the Kubernetes CA bundle is not valid PEM")
		}
		transport.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	}
	if config.InsecureSkipVerify {
		if transport.TLSClientConfig == nil {
			transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
		}
		transport.TLSClientConfig.InsecureSkipVerify = true
	}
	return &kubeClient{
		baseURL: baseURL, token: token, namespace: namespace,
		http: &http.Client{Timeout: 30 * time.Second, Transport: transport},
	}, nil
}

// net_JoinHostPort avoids importing net for one call while still bracketing
// IPv6 literals correctly.
func net_JoinHostPort(host, port string) string {
	if strings.Contains(host, ":") {
		return "[" + host + "]:" + port
	}
	return host + ":" + port
}

type kubeStatusError struct {
	Code    int
	Reason  string
	Message string
}

func (e kubeStatusError) Error() string {
	return fmt.Sprintf("kubernetes api: %d %s: %s", e.Code, e.Reason, e.Message)
}

func isNotFound(err error) bool {
	var status kubeStatusError
	return errors.As(err, &status) && status.Code == http.StatusNotFound
}

func isAlreadyExists(err error) bool {
	var status kubeStatusError
	return errors.As(err, &status) && status.Code == http.StatusConflict
}

func (c *kubeClient) do(ctx context.Context, method, path string, body, out any) error {
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(encoded)
	}
	request, err := http.NewRequestWithContext(ctx, method, c.baseURL+path, reader)
	if err != nil {
		return err
	}
	if c.token != "" {
		request.Header.Set("Authorization", "Bearer "+c.token)
	}
	request.Header.Set("Accept", "application/json")
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := c.http.Do(request)
	if err != nil {
		return fmt.Errorf("kubernetes api %s %s: %w", method, path, err)
	}
	defer response.Body.Close()
	payload, err := io.ReadAll(io.LimitReader(response.Body, 8<<20))
	if err != nil {
		return fmt.Errorf("read kubernetes response: %w", err)
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		status := kubeStatusError{Code: response.StatusCode}
		var decoded struct {
			Reason  string `json:"reason"`
			Message string `json:"message"`
		}
		if json.Unmarshal(payload, &decoded) == nil {
			status.Reason, status.Message = decoded.Reason, decoded.Message
		}
		return status
	}
	if out != nil {
		return json.Unmarshal(payload, out)
	}
	return nil
}

func (c *kubeClient) createPod(ctx context.Context, pod map[string]any) error {
	return c.do(ctx, http.MethodPost, "/api/v1/namespaces/"+c.namespace+"/pods", pod, nil)
}

func (c *kubeClient) getPod(ctx context.Context, name string) (podStatus, error) {
	var pod struct {
		Status podStatus `json:"status"`
	}
	err := c.do(ctx, http.MethodGet, "/api/v1/namespaces/"+c.namespace+"/pods/"+name, nil, &pod)
	return pod.Status, err
}

func (c *kubeClient) deletePod(ctx context.Context, name string, graceSeconds int) error {
	body := map[string]any{
		"apiVersion":         "v1",
		"kind":               "DeleteOptions",
		"gracePeriodSeconds": graceSeconds,
		"propagationPolicy":  "Background",
	}
	return c.do(ctx, http.MethodDelete, "/api/v1/namespaces/"+c.namespace+"/pods/"+name, body, nil)
}

func (c *kubeClient) createSecret(ctx context.Context, secret map[string]any) error {
	return c.do(ctx, http.MethodPost, "/api/v1/namespaces/"+c.namespace+"/secrets", secret, nil)
}

func (c *kubeClient) deleteSecret(ctx context.Context, name string) error {
	return c.do(ctx, http.MethodDelete, "/api/v1/namespaces/"+c.namespace+"/secrets/"+name, nil, nil)
}

func (c *kubeClient) applyNetworkPolicy(ctx context.Context, policy map[string]any) error {
	path := "/apis/networking.k8s.io/v1/namespaces/" + c.namespace + "/networkpolicies"
	err := c.do(ctx, http.MethodPost, path, policy, nil)
	if isAlreadyExists(err) {
		return nil
	}
	return err
}

// podStatus is the slice of a Pod's status this runtime reads.
type podStatus struct {
	Phase             string            `json:"phase"`
	PodIP             string            `json:"podIP"`
	ContainerStatuses []containerStatus `json:"containerStatuses"`
}

type containerStatus struct {
	Name  string `json:"name"`
	Ready bool   `json:"ready"`
	State struct {
		Waiting *struct {
			Reason  string `json:"reason"`
			Message string `json:"message"`
		} `json:"waiting"`
		Running *struct {
			StartedAt string `json:"startedAt"`
		} `json:"running"`
		Terminated *struct {
			ExitCode int    `json:"exitCode"`
			Reason   string `json:"reason"`
		} `json:"terminated"`
	} `json:"state"`
}

// exitCode reports the agent container's exit status, or false while it is
// still running.
func (s podStatus) exitCode() (int, bool) {
	for _, container := range s.ContainerStatuses {
		if container.Name != agentContainerName {
			continue
		}
		if container.State.Terminated != nil {
			return container.State.Terminated.ExitCode, true
		}
		return 0, false
	}
	// No container status yet; fall back to the pod phase.
	switch s.Phase {
	case "Succeeded":
		return 0, true
	case "Failed":
		return 1, true
	}
	return 0, false
}
