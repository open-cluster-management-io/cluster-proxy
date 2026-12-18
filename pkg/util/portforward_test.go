package util

import (
	"context"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/rest"
	"k8s.io/streaming/pkg/httpstream"
	"k8s.io/streaming/pkg/httpstream/spdy"
)

func TestPortForwardListenerReadyBeforeFirstTunnel(t *testing.T) {
	ready := &atomic.Value{}
	ready.Store(false)
	proxy := NewRoundRobinLocalProxy(&rest.Config{}, ready, "hub", "", 0)
	stop, err := proxy.Listen(t.Context())
	requireNoError(t, err)
	assert.Equal(t, true, ready.Load())
	stop()
	stop()
	assert.Equal(t, false, ready.Load())
}

func TestPortForwardSetupFailureClosesAgentConnection(t *testing.T) {
	proxy := &roundRobin{restConfig: &rest.Config{TLSClientConfig: rest.TLSClientConfig{CAData: []byte("invalid")}}}
	local, agent := net.Pipe()
	defer agent.Close()
	assert.NoError(t, agent.SetReadDeadline(time.Now().Add(time.Second)))
	assert.Error(t, proxy.handle(t.Context(), t.Context(), local))
	_, err := agent.Read(make([]byte, 1))
	assert.ErrorIs(t, err, io.EOF)
}

type transientAcceptFailure struct {
	net.Listener
	err error
}

func (l *transientAcceptFailure) Accept() (net.Conn, error) {
	if l.err != nil {
		err := l.err
		l.err = nil
		return nil, &net.OpError{Op: "accept", Net: "tcp", Err: err}
	}
	return l.Listener.Accept()
}

func TestPortForwardRetriesTransientAcceptFailure(t *testing.T) {
	for _, failure := range []syscall.Errno{syscall.EMFILE, syscall.ENOBUFS, syscall.ENOMEM, syscall.EPROTO} {
		t.Run(failure.Error(), func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			requireNoError(t, err)
			defer listener.Close()
			client, err := net.Dial("tcp", listener.Addr().String())
			requireNoError(t, err)
			defer client.Close()
			conn, err := acceptProxyConnection(t.Context(), &transientAcceptFailure{Listener: listener, err: failure})
			requireNoError(t, err)
			conn.Close()
		})
	}
}

func TestPortForwardCancelDuringAcceptBackoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		result := make(chan error, 1)
		go func() {
			_, err := acceptProxyConnection(ctx, &transientAcceptFailure{err: syscall.ENOBUFS})
			result <- err
		}()
		synctest.Wait()
		cancel()
		assert.ErrorIs(t, <-result, context.Canceled)
	})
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

// Run the real port forwarder against a TLS hub that also offers HTTP/2.
// The port-forward request must use HTTP/1.1 to upgrade to SPDY.
func startPortForward(t *testing.T, ctx context.Context, drainTimeout time.Duration, forward http.HandlerFunc) (net.Conn, func()) {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/namespaces/hub/pods", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"kind":"PodList","apiVersion":"v1","items":[{"metadata":{"name":"server"},
			"status":{"phase":"Running","conditions":[{"type":"Ready","status":"True"}]}}]}`)
	})
	mux.HandleFunc("POST /api/v1/namespaces/hub/pods/server/portforward", func(w http.ResponseWriter, req *http.Request) {
		assert.Equal(t, "Bearer test-agent", req.Header.Get("Authorization"))
		if _, err := httpstream.Handshake(req, w, []string{PortForwardProtocolV1Name}); err != nil {
			t.Error(err)
			return
		}
		forward(w, req)
	})
	hub := httptest.NewUnstartedServer(mux)
	hub.EnableHTTP2 = true
	hub.StartTLS()
	t.Cleanup(hub.Close)
	config := &rest.Config{Host: hub.URL, BearerToken: "test-agent"}
	config.CAData = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: hub.Certificate().Raw})
	proxy := &roundRobin{restConfig: config, ready: &atomic.Value{}, proxyServerNamespace: "hub", targetPort: 8091}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	requireNoError(t, err)
	stop := proxy.serve(ctx, listener, drainTimeout)
	t.Cleanup(stop)
	client, err := net.Dial("tcp", listener.Addr().String())
	requireNoError(t, err)
	t.Cleanup(func() { client.Close() })
	requireNoError(t, client.SetDeadline(time.Now().Add(5*time.Second)))
	return client, stop
}

func waitForSignal(t *testing.T, done <-chan struct{}) {
	t.Helper()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for port forward")
	}
}

func TestPortForwardStopCancelsSetup(t *testing.T) {
	for _, stage := range []string{"upgrade", "data stream"} {
		t.Run(stage, func(t *testing.T) {
			waiting := make(chan struct{})
			disconnected := make(chan struct{})
			client, stop := startPortForward(t, t.Context(), 30*time.Second, func(w http.ResponseWriter, req *http.Request) {
				defer close(disconnected)
				if stage == "upgrade" {
					close(waiting)
					select {
					case <-req.Context().Done():
					case <-t.Context().Done():
					}
					return
				}
				conn := spdy.NewResponseUpgrader().UpgradeResponse(w, req, func(s httpstream.Stream, _ <-chan struct{}) error {
					if s.Headers().Get(corev1.StreamType) == corev1.StreamTypeData {
						close(waiting)
						<-disconnected // withhold the acknowledgement
					}
					return nil
				})
				if conn != nil {
					defer conn.Close()
					<-conn.CloseChan()
				}
			})
			waitForSignal(t, waiting)
			stopped := make(chan struct{})
			go func() {
				stop()
				close(stopped)
			}()
			waitForSignal(t, stopped)
			waitForSignal(t, disconnected)
			_, err := client.Read(make([]byte, 1))
			assert.ErrorIs(t, err, io.EOF)
		})
	}
}

func serveDataStream(serve func(httpstream.Stream)) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		conn := spdy.NewResponseUpgrader().UpgradeResponse(w, req, func(s httpstream.Stream, replied <-chan struct{}) error {
			if s.Headers().Get(corev1.StreamType) == corev1.StreamTypeData {
				go func() {
					<-replied
					defer s.Close()
					serve(s)
				}()
			}
			return nil
		})
		if conn != nil {
			defer conn.Close()
			<-conn.CloseChan()
		}
	}
}

func echoStream(s httpstream.Stream) {
	_, _ = io.Copy(s, s)
}

func checkPortForwardEcho(t *testing.T, client net.Conn, message string) {
	t.Helper()
	_, err := io.WriteString(client, message)
	requireNoError(t, err)
	response := make([]byte, len(message))
	_, err = io.ReadFull(client, response)
	requireNoError(t, err)
	assert.Equal(t, message, string(response))
}

func TestPortForwardDrainsEstablishedTunnel(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	client, stop := startPortForward(t, ctx, 30*time.Second, serveDataStream(echoStream))
	checkPortForwardEcho(t, client, "connected")
	cancel()
	assert.Eventually(t, func() bool {
		conn, err := net.DialTimeout("tcp", client.RemoteAddr().String(), time.Second)
		if err != nil {
			return true
		}
		conn.Close()
		return false
	}, 5*time.Second, 10*time.Millisecond)
	checkPortForwardEcho(t, client, "draining")
	requireNoError(t, client.Close())
	stop()
}

func TestPortForwardClosesTunnelAtDrainDeadline(t *testing.T) {
	client, stop := startPortForward(t, t.Context(), 50*time.Millisecond, serveDataStream(echoStream))
	checkPortForwardEcho(t, client, "connected")
	stop()
	_, err := client.Read(make([]byte, 1))
	assert.ErrorIs(t, err, io.EOF)
}

func TestPortForwardDeliversResponseAfterClientHalfClose(t *testing.T) {
	client, _ := startPortForward(t, t.Context(), 30*time.Second, serveDataStream(func(s httpstream.Stream) {
		request, err := io.ReadAll(s)
		assert.NoError(t, err)
		assert.Equal(t, "request", string(request))
		_, err = io.WriteString(s, "response")
		assert.NoError(t, err)
	}))
	_, err := io.WriteString(client, "request")
	requireNoError(t, err)
	requireNoError(t, client.(*net.TCPConn).CloseWrite())
	response, err := io.ReadAll(client)
	requireNoError(t, err)
	assert.Equal(t, "response", string(response))
}

func requireNoError(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
