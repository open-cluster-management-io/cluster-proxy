// TODO (skeeey) move this to the util package
package config

import (
	"cmp"
	"strings"

	addonv1beta1 "open-cluster-management.io/api/addon/v1beta1"
	proxyv1alpha1 "open-cluster-management.io/cluster-proxy/pkg/apis/proxy/v1alpha1"
)

// AgentImageName overrides the image for addon-agent and service-proxy.
// The manager's --agent-image-name flag defaults to the build-time value.
// If AgentImageName is empty, both containers follow spec.proxyAgent.image.
var AgentImageName string

var DefaultAddonInstallNamespace = "open-cluster-management-cluster-proxy"

func GetParsedAgentImage(defaultImage string) (string, string, string, error) {
	return ParseImage(cmp.Or(AgentImageName, defaultImage))
}

func ParseImage(imageName string) (string, string, string, error) {
	imgParts := strings.Split(imageName, "/")

	registry := strings.Join(imgParts[0:len(imgParts)-1], "/")

	parts := strings.Split(imgParts[len(imgParts)-1], ":")
	image := parts[0]

	tag := "latest"
	if len(parts) >= 2 {
		tag = parts[len(parts)-1]
	}

	return registry, image, tag, nil
}

func IsManagedProxyConfiguration(gr addonv1beta1.ConfigGroupResource) bool {
	if gr.Group != proxyv1alpha1.GroupVersion.Group {
		return false
	}

	if gr.Resource != "managedproxyconfigurations" {
		return false
	}

	return true
}
