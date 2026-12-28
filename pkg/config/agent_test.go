package config

import (
	"testing"
)

func TestGetParsedAgentImage(t *testing.T) {
	original := AgentImageName
	t.Cleanup(func() { AgentImageName = original })
	testcases := []struct {
		agentImageName string
		expectErr      bool
		registry       string
		image          string
		tag            string
	}{
		{
			// no registry
			// no tag
			"open-cluster-management.io/cluster-proxy-agent",
			false,
			"open-cluster-management.io",
			"cluster-proxy-agent",
			"latest",
		},
		{
			// no tag
			"quay.io/open-cluster-management.io/cluster-proxy-agent",
			false,
			"quay.io/open-cluster-management.io",
			"cluster-proxy-agent",
			"latest",
		},
		{
			"quay.io/open-cluster-management.io/cluster-proxy-agent:v0.1.0",
			false,
			"quay.io/open-cluster-management.io",
			"cluster-proxy-agent",
			"v0.1.0",
		},
		{
			// registry with port
			"quay.io:443/open-cluster-management.io/cluster-proxy-agent:v0.1.0",
			false,
			"quay.io:443/open-cluster-management.io",
			"cluster-proxy-agent",
			"v0.1.0",
		},
		{
			// registry with port
			// no tag
			"quay.io:443/open-cluster-management.io/cluster-proxy-agent",
			false,
			"quay.io:443/open-cluster-management.io",
			"cluster-proxy-agent",
			"latest",
		},
		{
			// empty image name
			"",
			false,
			"quay.io/open-cluster-management.io",
			"cluster-proxy-agent",
			"latest",
		},
	}

	for _, c := range testcases {
		AgentImageName = c.agentImageName
		r, i, tag, err := GetParsedAgentImage("quay.io/open-cluster-management.io/cluster-proxy-agent")
		if err != nil {
			if c.expectErr {
				continue
			}
			t.Errorf("GetParsedAgentImage() error: %v", err)
		}

		if r != c.registry || i != c.image || tag != c.tag {
			t.Errorf("expect %s, %s, %s, but get %s, %s, %s", c.registry, c.image, c.tag, r, i, tag)
		}
	}
}

func TestAgentImageFollowsConfigurationUpdatesWithoutAnOverride(t *testing.T) {
	original := AgentImageName
	t.Cleanup(func() { AgentImageName = original })
	AgentImageName = ""
	for _, version := range []string{"v1", "v2"} {
		_, _, tag, err := GetParsedAgentImage("example.org/agent:" + version)
		if err != nil || tag != version {
			t.Fatalf("expected agent %s, got %q (error %v)", version, tag, err)
		}
	}
}
