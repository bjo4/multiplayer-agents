package worker

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
)

// The egress proxy is only a boundary if an Agent cannot route around it. Under
// Docker that comes from an internal network with no route out; under
// Kubernetes it comes from the NetworkPolicy the worker writes. A policy object
// is inert on a CNI that does not enforce it, so these tests assert the block
// actually happens rather than that the object exists.
//
// They need a cluster whose CNI enforces NetworkPolicy — Calico, Cilium, or
// Antrea — and are skipped otherwise:
//
//	KUBERNETES_POLICY_ENFORCED=true go test ./internal/worker -run IntegrationPolicy
func policyRuntime(t *testing.T) *Kubernetes {
	t.Helper()
	if envOr("KUBERNETES_POLICY_ENFORCED", "") != "true" {
		t.Skip("set KUBERNETES_POLICY_ENFORCED=true on a cluster whose CNI enforces NetworkPolicy")
	}
	runtime := integrationRuntime(t)
	if err := runtime.EnsureNetworkPolicy(context.Background()); err != nil {
		t.Fatalf("EnsureNetworkPolicy: %v", err)
	}
	return runtime
}

// probePod runs one shell command and reports its exit code. labels decide
// whether the egress policy applies to it.
func probePod(t *testing.T, runtime *Kubernetes, name string, labels map[string]string, script string) int {
	t.Helper()
	pod := map[string]any{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata": map[string]any{
			"name":      name,
			"namespace": runtime.Namespace(),
			"labels":    labels,
		},
		"spec": map[string]any{
			"restartPolicy": "Never",
			"containers": []any{map[string]any{
				"name":            agentContainerName,
				"image":           "busybox:1.37",
				"imagePullPolicy": "IfNotPresent",
				"command":         []string{"sh", "-c", script},
			}},
		},
	}
	t.Cleanup(func() {
		_ = runtime.client.deletePod(context.Background(), name, 0)
	})
	if err := runtime.client.createPod(context.Background(), pod); err != nil {
		t.Fatalf("create probe pod: %v", err)
	}

	deadline := time.Now().Add(120 * time.Second)
	for time.Now().Before(deadline) {
		status, err := runtime.client.getPod(context.Background(), name)
		if err != nil {
			t.Fatalf("read probe pod: %v", err)
		}
		if code, done := status.exitCode(); done {
			return code
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Fatalf("probe pod %s never finished", name)
	return -1
}

func sessionProbeLabels() map[string]string {
	return sessionLabels(uuid.NewString())
}

// controlPlaneStandIn starts a listener carrying the label the policy allows
// egress to, and returns its address. The real Control Plane carries the same
// label; see the Helm chart.
func controlPlaneStandIn(t *testing.T, runtime *Kubernetes) string {
	t.Helper()
	name := "policy-control-plane-" + uuid.NewString()[:8]
	pod := map[string]any{
		"apiVersion": "v1",
		"kind":       "Pod",
		"metadata": map[string]any{
			"name":      name,
			"namespace": runtime.Namespace(),
			"labels": map[string]string{
				"app.kubernetes.io/name": "agent-platform-control-plane",
			},
		},
		"spec": map[string]any{
			"restartPolicy": "Never",
			"containers": []any{map[string]any{
				"name":            agentContainerName,
				"image":           "busybox:1.37",
				"imagePullPolicy": "IfNotPresent",
				// Answer repeatedly so the probe is not racing a single accept.
				"command": []string{"sh", "-c", "while true; do echo ok | nc -l -p 8080; done"},
			}},
		},
	}
	t.Cleanup(func() {
		_ = runtime.client.deletePod(context.Background(), name, 0)
	})
	if err := runtime.client.createPod(context.Background(), pod); err != nil {
		t.Fatalf("create control plane stand-in: %v", err)
	}

	deadline := time.Now().Add(120 * time.Second)
	for time.Now().Before(deadline) {
		status, err := runtime.client.getPod(context.Background(), name)
		if err != nil {
			t.Fatalf("read control plane stand-in: %v", err)
		}
		if status.Phase == "Running" && status.PodIP != "" {
			// Give the listener a moment to bind.
			time.Sleep(2 * time.Second)
			return status.PodIP
		}
		time.Sleep(500 * time.Millisecond)
	}
	t.Fatal("the control plane stand-in never started")
	return ""
}

// externalProbe dials a public address by IP. Using an address rather than a
// name keeps DNS out of the result: a name would fail to resolve and look
// identical to a blocked connection, which is how this test could pass without
// the policy doing anything.
//
// It also models the actual threat. The danger is not that an Agent cannot
// reach the API server; it is that an Agent ignores HTTP_PROXY and talks
// straight to the internet, past the Manifest allowlist.
const externalProbe = "nc -z -w 5 1.1.1.1 443"

func TestIntegrationPolicyBlocksDirectEgressFromAnAgentPod(t *testing.T) {
	runtime := policyRuntime(t)

	// Positive control first. Without it, "blocked" could equally mean the
	// cluster has no route out, and the test would pass while proving nothing.
	unrestricted := probePod(t, runtime, "policy-unlabelled-"+uuid.NewString()[:8],
		map[string]string{"agent-platform/probe": "unrestricted"}, externalProbe)
	if unrestricted != 0 {
		t.Skipf("an unlabelled pod has no route out either (exit %d); "+
			"this cluster cannot distinguish policy enforcement from no connectivity", unrestricted)
	}

	restricted := probePod(t, runtime, "policy-session-"+uuid.NewString()[:8],
		sessionProbeLabels(), externalProbe)
	if restricted == 0 {
		t.Fatal("an Agent pod reached the internet directly; the Manifest egress " +
			"allowlist can be bypassed by ignoring the proxy")
	}
}

func TestIntegrationPolicyAllowsTheControlPlane(t *testing.T) {
	runtime := policyRuntime(t)
	address := controlPlaneStandIn(t, runtime)

	// The Agent Protocol, the model gateway, and the egress proxy all live
	// behind this, so the policy has to let it through.
	code := probePod(t, runtime, "policy-allowed-"+uuid.NewString()[:8],
		sessionProbeLabels(), "nc -z -w 5 "+address+" 8080")
	if code != 0 {
		t.Fatalf("an Agent pod could not reach the Control Plane (exit %d); "+
			"the policy is too strict and Sessions would not run", code)
	}
}

// DNS is explicitly allowed, because without it the proxy host cannot be
// resolved and every Session would fail to start.
//
// The query uses a fully qualified name: busybox nslookup does not apply the
// pod's search domains the way a normal resolver does, and a short name returns
// NXDOMAIN even with no policy in place.
const dnsProbe = "nslookup kubernetes.default.svc.cluster.local"

func TestIntegrationPolicyAllowsDNS(t *testing.T) {
	runtime := policyRuntime(t)

	unrestricted := probePod(t, runtime, "policy-dns-open-"+uuid.NewString()[:8],
		map[string]string{"agent-platform/probe": "unrestricted"}, dnsProbe)
	if unrestricted != 0 {
		t.Skipf("DNS does not work in this cluster even without policy (exit %d)", unrestricted)
	}

	restricted := probePod(t, runtime, "policy-dns-"+uuid.NewString()[:8],
		sessionProbeLabels(), dnsProbe)
	if restricted != 0 {
		t.Fatalf("an Agent pod could not resolve DNS (exit %d); "+
			"the egress proxy host would be unresolvable and no Session could start", restricted)
	}
}
