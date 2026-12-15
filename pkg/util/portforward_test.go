package util

import (
	"io"
	"net"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
)

func TestPortForwardSetupFailureClosesAgentConnection(t *testing.T) {
	proxy := &roundRobin{restConfig: &rest.Config{TLSClientConfig: rest.TLSClientConfig{CAData: []byte("invalid")}}}
	local, agent := net.Pipe()
	defer agent.Close()
	assert.NoError(t, agent.SetReadDeadline(time.Now().Add(time.Second)))
	assert.Error(t, proxy.handle(t.Context(), local))
	_, err := agent.Read(make([]byte, 1))
	assert.ErrorIs(t, err, io.EOF)
}

func TestPortForwardWaitsForReadyServer(t *testing.T) {
	pod := &corev1.Pod{Status: corev1.PodStatus{Phase: corev1.PodRunning}}
	assert.False(t, readyProxyServer(pod))
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionFalse}}
	assert.False(t, readyProxyServer(pod))
	pod.Status.Conditions[0].Status = corev1.ConditionTrue
	assert.True(t, readyProxyServer(pod))
	now := metav1.Now()
	pod.DeletionTimestamp = &now
	assert.False(t, readyProxyServer(pod))
}
