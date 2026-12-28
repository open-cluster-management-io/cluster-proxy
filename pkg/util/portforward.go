package util

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/runtime"
	coreclient "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"
	"k8s.io/klog/v2"
	"k8s.io/streaming/pkg/httpstream"
	"k8s.io/streaming/pkg/httpstream/spdy"
)

type LocalProxyServer interface {
	// Listen starts accepting local connections. Canceling ctx or calling
	// the returned stop function closes the listener and clears readiness.
	// Stop waits up to 30 seconds for established tunnels to drain.
	Listen(ctx context.Context) (func(), error)
}

// PortForwardProtocolV1Name is the subprotocol used for port forwarding.
const PortForwardProtocolV1Name = "portforward.k8s.io"

// NewRoundRobinLocalProxy forwards local connections to ready proxy-server Pods.
// Listen sets readiness to true as soon as the listener binds, before the
// first tunnel connects. The proxy-agent checks tunnel availability separately.
func NewRoundRobinLocalProxy(
	restConfig *rest.Config,
	readiness *atomic.Value,
	podNamespace,
	podSelector string,
	targetPort int32) LocalProxyServer {
	return NewRoundRobinLocalProxyWithReqId(
		restConfig,
		readiness,
		podNamespace,
		podSelector,
		targetPort,
		0,
	)
}

// NewRoundRobinLocalProxyWithReqId is like NewRoundRobinLocalProxy with a
// specified initial request ID.
func NewRoundRobinLocalProxyWithReqId( //nolint:revive // exported name is part of the public API
	restConfig *rest.Config,
	readiness *atomic.Value,
	podNamespace,
	podSelector string,
	targetPort int32,
	reqId int) LocalProxyServer { //nolint:revive // parameter name matches public API
	return &roundRobin{
		restConfig:           restConfig,
		proxyServerNamespace: podNamespace,
		podSelector:          podSelector,
		targetPort:           targetPort,
		reqID:                reqId,
		ready:                readiness,
	}
}

var _ LocalProxyServer = &roundRobin{}

type roundRobin struct {
	proxyServerNamespace string
	podSelector          string
	targetPort           int32

	restConfig *rest.Config
	lock       sync.Mutex
	reqID      int
	ready      *atomic.Value
}

func (r *roundRobin) Listen(ctx context.Context) (func(), error) {
	listener, err := net.Listen("tcp", net.JoinHostPort("localhost", strconv.Itoa(int(r.targetPort))))
	if err != nil {
		return nil, fmt.Errorf("listen for port forwards: %w", err)
	}
	klog.V(4).Infof("Started local proxy server at %s", listener.Addr())
	return r.serve(ctx, listener, 30*time.Second), nil
}

func (r *roundRobin) serve(ctx context.Context, listener net.Listener, drainTimeout time.Duration) func() {
	// ANP sends its drain notification over established tunnels after SIGTERM.
	// Only new connections and unfinished handshakes should stop immediately.
	setupCtx, stopSetup := context.WithCancel(ctx)
	streamCtx, stopStreams := context.WithCancel(context.WithoutCancel(ctx))
	r.ready.Store(true)
	drained := make(chan struct{})
	go func() {
		var active sync.WaitGroup
		for {
			conn, err := acceptProxyConnection(setupCtx, listener)
			if err != nil {
				break
			}
			active.Go(func() {
				if err := r.handle(setupCtx, streamCtx, conn); err != nil && setupCtx.Err() == nil {
					runtime.HandleError(fmt.Errorf("forwarding port %d: %w", r.targetPort, err))
				}
			})
		}
		stopSetup()
		active.Wait()
		close(drained)
	}()

	stopped := make(chan struct{})
	context.AfterFunc(setupCtx, func() {
		r.ready.Store(false)
		listener.Close()
		select {
		case <-drained:
		case <-time.After(drainTimeout):
			klog.V(2).Info("Port-forward drain period ended, closing remaining tunnels")
		}
		stopStreams()
		close(stopped)
	})
	return func() {
		stopSetup()
		<-stopped
	}
}

// Accept can report errors for individual connections even when the listener
// is still usable. Back off until it recovers or shutdown closes the listener.
func acceptProxyConnection(ctx context.Context, listener net.Listener) (net.Conn, error) {
	for delay := 5 * time.Millisecond; ; delay = min(2*delay, time.Second) {
		conn, err := listener.Accept()
		if err == nil || errors.Is(err, net.ErrClosed) || ctx.Err() != nil {
			return conn, err
		}
		klog.Warningf("Accepting proxy connection: %v, retrying in %s", err, delay)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(delay):
		}
	}
}

func readyProxyServer(pod *corev1.Pod) bool {
	return pod.DeletionTimestamp == nil && pod.Status.Phase == corev1.PodRunning &&
		slices.ContainsFunc(pod.Status.Conditions, func(c corev1.PodCondition) bool {
			return c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue
		})
}

func (r *roundRobin) selectReadyProxyServer(ctx context.Context) (string, error) {
	client, err := coreclient.NewForConfig(r.restConfig)
	if err != nil {
		return "", fmt.Errorf("create hub client: %w", err)
	}
	pods, err := client.Pods(r.proxyServerNamespace).List(ctx, metav1.ListOptions{
		LabelSelector: r.podSelector,
	})
	if err != nil {
		return "", fmt.Errorf("list proxy server pods: %w", err)
	}
	var candidates []string
	for i := range pods.Items {
		if readyProxyServer(&pods.Items[i]) {
			candidates = append(candidates, pods.Items[i].Name)
		}
	}
	if len(candidates) == 0 {
		return "", errors.New("no ready proxy server pods found")
	}

	pod := candidates[rand.Intn(len(candidates))]
	klog.Infof("Forwarding to pod %s", pod)
	return client.RESTClient().Post().Namespace(r.proxyServerNamespace).
		Resource("pods").Name(pod).SubResource("portforward").URL().String(), nil
}

// Use the HTTP transport for the upgrade so canceling ctx interrupts the wait
// for response headers. The SPDY dialer reads the response directly from TCP.
func (r *roundRobin) openPortForward(ctx context.Context, endpoint string) (net.Conn, error) {
	config := *r.restConfig
	config.NextProtos = []string{"http/1.1"}
	transport, err := rest.TransportFor(&config)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set(httpstream.HeaderConnection, "Upgrade")
	req.Header.Set(httpstream.HeaderUpgrade, spdy.HeaderSpdy31)
	req.Header.Set(httpstream.HeaderProtocolVersion, PortForwardProtocolV1Name)
	resp, err := transport.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	body, ok := resp.Body.(io.ReadWriteCloser)
	if resp.StatusCode != http.StatusSwitchingProtocols || !ok ||
		!strings.EqualFold(resp.Header.Get(httpstream.HeaderUpgrade), spdy.HeaderSpdy31) {
		resp.Body.Close()
		return nil, fmt.Errorf("expected SPDY upgrade, got %s with Upgrade %q", resp.Status, resp.Header.Get(httpstream.HeaderUpgrade))
	}
	return upgradedConn{body}, nil
}

func (r *roundRobin) handle(setupCtx, streamCtx context.Context, local net.Conn) error {
	defer local.Close()
	endpoint, err := r.selectReadyProxyServer(setupCtx)
	if err != nil {
		return err
	}
	upstream, err := r.openPortForward(setupCtx, endpoint)
	if err != nil {
		return fmt.Errorf("upgrade port forward: %w", err)
	}
	streams, err := spdy.NewClientConnectionWithPings(upstream, 5*time.Second)
	if err != nil {
		return fmt.Errorf("start SPDY connection: %w", err)
	}
	defer func() {
		// Close the socket first so a stalled peer cannot block stream resets.
		upstream.Close()
		streams.Close()
	}()

	// CreateStream can wait for an acknowledgement even after the socket
	// closes. Let shutdown release both sockets without waiting for that timer.
	dataStream := make(chan httpstream.Stream, 1)
	remoteError := make(chan error, 1)
	go func() {
		if err := r.openStreams(streams, dataStream); err != nil {
			remoteError <- err
		}
	}()
	select {
	case <-setupCtx.Done():
		return setupCtx.Err()
	case err := <-remoteError:
		return err
	case stream := <-dataStream:
		return forwardStreams(streamCtx, local, stream, remoteError)
	}
}

// openStreams publishes the data stream when both streams are ready, then
// reports any forwarding error sent by the server.
func (r *roundRobin) openStreams(conn httpstream.Connection, data chan<- httpstream.Stream) error {
	r.lock.Lock()
	id := r.reqID
	r.reqID++
	r.lock.Unlock()

	headers := http.Header{}
	headers.Set(corev1.PortHeader, strconv.Itoa(int(r.targetPort)))
	headers.Set(corev1.PortForwardRequestIDHeader, strconv.Itoa(id))
	headers.Set(corev1.StreamType, corev1.StreamTypeError)
	errorStream, err := conn.CreateStream(headers)
	if err != nil {
		return fmt.Errorf("create error stream: %w", err)
	}
	if err := errorStream.Close(); err != nil {
		return fmt.Errorf("close error stream for writing: %w", err)
	}

	headers.Set(corev1.StreamType, corev1.StreamTypeData)
	dataStream, err := conn.CreateStream(headers)
	if err != nil {
		return fmt.Errorf("create data stream: %w", err)
	}
	data <- dataStream

	message, err := io.ReadAll(errorStream)
	if err != nil {
		return fmt.Errorf("read error stream: %w", err)
	}
	if len(message) > 0 {
		return fmt.Errorf("remote port forward failed: %s", message)
	}
	return nil
}

func forwardStreams(ctx context.Context, conn net.Conn, stream io.ReadWriteCloser, remoteError <-chan error) error {
	localError := make(chan error, 1)
	remoteDone := make(chan error, 1)
	go func() {
		_, err := io.Copy(conn, stream)
		remoteDone <- err
	}()
	go func() {
		// A local half-close ends only the request. Let the remote side
		// finish its response before closing the connection.
		_, err := io.Copy(stream, conn)
		if closeErr := stream.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			localError <- err
		}
	}()

	select {
	case <-ctx.Done():
		return nil
	case err := <-remoteDone:
		return err
	case err := <-localError:
		return err
	case err := <-remoteError:
		return err
	}
}

// A 101 response body provides bidirectional I/O but exposes neither the
// socket addresses nor deadlines. SPDY uses the connection for I/O only.
type upgradedConn struct {
	io.ReadWriteCloser
}

func (upgradedConn) LocalAddr() net.Addr              { return nil }
func (upgradedConn) RemoteAddr() net.Addr             { return nil }
func (upgradedConn) SetDeadline(time.Time) error      { return errors.ErrUnsupported }
func (upgradedConn) SetReadDeadline(time.Time) error  { return errors.ErrUnsupported }
func (upgradedConn) SetWriteDeadline(time.Time) error { return errors.ErrUnsupported }
