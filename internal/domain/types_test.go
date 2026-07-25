package domain

import "testing"

func TestSessionTransitions(t *testing.T) {
	valid := [][2]SessionState{
		{SessionQueued, SessionProvisioning},
		{SessionProvisioning, SessionRunning},
		{SessionRunning, SessionWaitingApproval},
		{SessionWaitingApproval, SessionRunning},
		{SessionRunning, SessionSucceeded},
	}
	for _, transition := range valid {
		if err := ValidateTransition(transition[0], transition[1]); err != nil {
			t.Errorf("expected %s -> %s to be valid: %v", transition[0], transition[1], err)
		}
	}
	if err := ValidateTransition(SessionSucceeded, SessionRunning); err == nil {
		t.Fatal("terminal session accepted a transition")
	}
}

func TestManifestSandboxDefaultsAreRequired(t *testing.T) {
	var manifest AgentManifest
	manifest.APIVersion = "agent-platform.io/v1alpha1"
	manifest.Kind = "Agent"
	manifest.Metadata.Name = "sample"
	manifest.Metadata.Version = "0.1.0"
	manifest.Runtime.Image = "sample:latest"
	manifest.Runtime.TimeoutSecs = 60
	manifest.Runtime.Resources = RuntimeResources{CPUs: 1, MemoryMB: 128, PIDsLimit: 32}
	if err := manifest.Validate(); err != nil {
		t.Fatal(err)
	}
	manifest.Secrets = []SecretBinding{{SecretRef: "provider", MountPath: "/tmp/key"}}
	if err := manifest.Validate(); err == nil {
		t.Fatal("secret mount outside the protected directory was accepted")
	}
}
