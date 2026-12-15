package util

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net"
	"net/http"
	"net/url"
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
	"k8s.io/client-go/transport/spdy"
	"k8s.io/klog/v2"
	"k8s.io/streaming/pkg/httpstream"
)

type LocalProxyServer interface {
	Listen(ctx context.Context) (func(), error)
}

// PortForwardProtocolV1Name is the subprotocol used for port forwarding.
const PortForwardProtocolV1Name = "portforward.k8s.io"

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
		lock:                 &sync.Mutex{},
		firstConnReceived:    readiness,
	}
}

var _ LocalProxyServer = &roundRobin{}

type roundRobin struct {
	proxyServerNamespace string
	podSelector          string
	targetPort           int32

	restConfig        *rest.Config
	lock              *sync.Mutex
	reqID             int
	firstConnReceived *atomic.Value
}

func (r *roundRobin) Listen(ctx context.Context) (func(), error) {
	klog.V(4).Infof("Started local proxy server at port %d", r.targetPort)
	listener, err := net.Listen(
		"tcp",
		net.JoinHostPort("localhost", strconv.Itoa(int(r.targetPort))))
	if err != nil {
		return nil, fmt.Errorf("unable to create listener: Error %s", err)
	}
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			default:
				conn, err := listener.Accept()
				if err != nil {
					if !strings.Contains(strings.ToLower(err.Error()), "use of closed network connection") {
						runtime.HandleError(fmt.Errorf("error accepting connection on port %d: %v", r.targetPort, err))
						continue
					}
				}
				if conn != nil {
					go func() {
						if err := r.handle(ctx, conn); err != nil {
							runtime.HandleError(fmt.Errorf("error handling connection: %v", err))
						}
					}()
				}
			}
		}
	}()
	return func() { listener.Close() }, nil

}

func readyProxyServer(pod *corev1.Pod) bool {
	return pod.DeletionTimestamp == nil && pod.Status.Phase == corev1.PodRunning &&
		slices.ContainsFunc(pod.Status.Conditions, func(c corev1.PodCondition) bool {
			return c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue
		})
}

func (r *roundRobin) selectReadyProxyServer(ctx context.Context) (*url.URL, error) {
	client, err := coreclient.NewForConfig(r.restConfig)
	if err != nil {
		return nil, fmt.Errorf("create hub client: %w", err)
	}
	pods, err := client.Pods(r.proxyServerNamespace).List(ctx, metav1.ListOptions{
		LabelSelector: r.podSelector,
	})
	if err != nil {
		return nil, fmt.Errorf("list proxy server pods: %w", err)
	}
	var candidates []string
	for i := range pods.Items {
		if readyProxyServer(&pods.Items[i]) {
			candidates = append(candidates, pods.Items[i].Name)
		}
	}
	if len(candidates) == 0 {
		return nil, errors.New("no ready proxy server pods found")
	}

	pod := candidates[rand.Intn(len(candidates))]
	klog.Infof("Forwarding to pod %s", pod)
	return client.RESTClient().Post().Namespace(r.proxyServerNamespace).
		Resource("pods").Name(pod).SubResource("portforward").URL(), nil
}

func (r *roundRobin) handle(ctx context.Context, conn net.Conn) error {
	defer conn.Close()
	endpoint, err := r.selectReadyProxyServer(ctx)
	if err != nil {
		return err
	}
	transport, upgrader, err := spdy.RoundTripperFor(r.restConfig)
	if err != nil {
		return err
	}

	r.lock.Lock()
	currentID := r.reqID
	r.reqID++
	r.lock.Unlock()

	dialer := spdy.NewDialer(upgrader, &http.Client{Transport: transport}, "POST", endpoint)
	streamConn, _, err := dialer.Dial(PortForwardProtocolV1Name)
	if err != nil {
		return err
	}
	defer streamConn.Close()

	// create error stream
	headers := http.Header{}
	headers.Set(corev1.StreamType, corev1.StreamTypeError)
	headers.Set(corev1.PortHeader, fmt.Sprintf("%d", r.targetPort))
	headers.Set(corev1.PortForwardRequestIDHeader, strconv.Itoa(currentID))

	errorStream, err := streamConn.CreateStream(headers)
	if err != nil {
		runtime.HandleError(fmt.Errorf("error creating error stream for port %d -> %d: %v", r.targetPort, r.targetPort, err))
		return err
	}
	// we're not writing to this stream
	errorStream.Close()

	errorChan := make(chan error)
	go func() {
		message, err := io.ReadAll(errorStream)
		switch {
		case err != nil:
			errorChan <- fmt.Errorf("error reading from error stream for port %d -> %d: %v", r.targetPort, r.targetPort, err)
		case len(message) > 0:
			errorChan <- fmt.Errorf("an error occurred forwarding %d -> %d: %v", r.targetPort, r.targetPort, string(message))
		}
		close(errorChan)
	}()

	// create data stream
	headers.Set(corev1.StreamType, corev1.StreamTypeData)
	dataStream, err := streamConn.CreateStream(headers)
	if err != nil {
		runtime.HandleError(fmt.Errorf("error creating forwarding stream for port %d -> %d: %v", r.targetPort, r.targetPort, err))
		return err
	}

	localError := make(chan struct{})
	remoteDone := make(chan struct{})

	go func() {
		// Copy from the remote side to the local port.
		if _, err := io.Copy(conn, dataStream); err != nil && !strings.Contains(err.Error(), "use of closed network connection") {
			runtime.HandleError(fmt.Errorf("error copying from remote stream to local connection: %v", err))
		}

		// inform the select below that the remote copy is done
		close(remoteDone)
	}()

	go func() {
		// inform server we're not sending any more data after copy unblocks
		defer dataStream.Close()

		// Copy from the local port to the remote side.
		if _, err := io.Copy(dataStream, conn); err != nil && !strings.Contains(err.Error(), "use of closed network connection") {
			runtime.HandleError(fmt.Errorf("error copying from local connection to remote stream: %v", err))
			// break out of the select below without waiting for the other copy to finish
			close(localError)
		}
	}()

	r.firstConnReceived.Store(true)

	for {
		select {
		case <-remoteDone:
			klog.V(6).Info("Connection closed from remote")
			return nil
		case <-localError:
			klog.V(6).Info("Connection closed due to local error")
			return nil
		case err := <-errorChan:
			if err != nil {
				runtime.HandleError(err)
			}
			klog.Infof("Connection closed due to error stream closed")
			return nil
		}
	}
}

var _ net.Conn = &conn{}

type conn struct {
	dataStream httpstream.Stream
}

func (c conn) Read(b []byte) (n int, err error) {
	return c.dataStream.Read(b)
}

func (c conn) Write(b []byte) (n int, err error) {
	return c.dataStream.Write(b)
}

func (c conn) Close() error {
	return c.dataStream.Close()
}

func (c conn) LocalAddr() net.Addr {
	return nil
}

func (c conn) RemoteAddr() net.Addr {
	return nil
}

func (c conn) SetDeadline(t time.Time) error {
	return errors.New("not implemented")
}

func (c conn) SetReadDeadline(t time.Time) error {
	return errors.New("not implemented")
}

func (c conn) SetWriteDeadline(t time.Time) error {
	return errors.New("not implemented")
}
