package utils

import (
	"context"
	"errors"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes/fake"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

type delayedCache struct {
	cache.Cache
	results  chan error
	requests []client.Object
}

func (c *delayedCache) GetInformer(ctx context.Context, obj client.Object, _ ...cache.InformerGetOption) (cache.Informer, error) {
	c.requests = append(c.requests, obj)
	select {
	case err := <-c.results:
		return nil, err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestControllerReadinessWaitsForSecretsAndStopsOnShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		c := &delayedCache{results: make(chan error)}
		close(c.results)
		secretsSynced := false
		readiness := &ControllerReadiness{
			Cache:         c,
			Watched:       []client.Object{&corev1.Pod{}},
			SecretsSynced: func() bool { return secretsSynced },
		}
		ready := readiness.Check(ctx)
		req := httptest.NewRequest("GET", "/readyz", nil)
		go func() { assert.NoError(t, readiness.Start(ctx)) }()

		synctest.Wait()
		assert.Error(t, ready(req))
		secretsSynced = true
		assert.NoError(t, ready(req))
		cancel()
		assert.Error(t, ready(req))
	})
}

func TestControllerReadinessStopsWhileWaitingForLastInformer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		c := &delayedCache{results: make(chan error)}
		readiness := &ControllerReadiness{
			Cache:         c,
			Watched:       []client.Object{&corev1.Pod{}, &corev1.Service{}},
			SecretsSynced: func() bool { return true },
		}
		done := make(chan error, 1)
		go func() { done <- readiness.Start(ctx) }()
		c.results <- nil
		synctest.Wait()
		assert.Error(t, readiness.Check(ctx)(httptest.NewRequest("GET", "/readyz", nil)))
		cancel()
		assert.NoError(t, <-done)
	})
}

func TestControllerReadinessRetriesOnlyTheFailedInformer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		c := &delayedCache{results: make(chan error, 3)}
		c.results <- nil
		c.results <- errors.New("API discovery failed")
		c.results <- nil
		pod, service := &corev1.Pod{}, &corev1.Service{}
		readiness := &ControllerReadiness{
			Cache:         c,
			Watched:       []client.Object{pod, service},
			SecretsSynced: func() bool { return true },
		}
		ready := readiness.Check(ctx)
		req := httptest.NewRequest("GET", "/readyz", nil)
		done := make(chan error, 1)
		go func() { done <- readiness.Start(ctx) }()

		synctest.Wait()
		assert.Error(t, ready(req))

		time.Sleep(10 * time.Second)
		synctest.Wait()
		assert.NoError(t, ready(req))

		cancel()
		assert.NoError(t, <-done)
		assert.Equal(t, []client.Object{pod, service, service}, c.requests)
	})
}

func TestControllerReadinessStopsBeforeRetry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		c := &delayedCache{results: make(chan error)}
		readiness := &ControllerReadiness{
			Cache:   c,
			Watched: []client.Object{&corev1.Pod{}},
		}
		done := make(chan error, 1)
		go func() { done <- readiness.Start(ctx) }()
		c.results <- errors.New("API discovery failed")
		synctest.Wait()
		start := time.Now()
		cancel()
		assert.NoError(t, <-done)
		assert.Zero(t, time.Since(start))
		assert.Len(t, c.requests, 1)
	})
}

func TestAfterSecretSyncDelaysReconciliationAndHonorsCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		factory := informers.NewSharedInformerFactory(fake.NewClientset(), 0)
		secrets := factory.Core().V1().Secrets().Informer()
		calls := 0
		r := AfterSecretSync(secrets, reconcile.Func(func(context.Context, reconcile.Request) (reconcile.Result, error) {
			calls++
			return reconcile.Result{}, nil
		}))

		canceled, stop := context.WithCancel(ctx)
		stop()
		_, err := r.Reconcile(canceled, reconcile.Request{})
		assert.ErrorIs(t, err, context.Canceled)

		done := make(chan error, 1)
		go func() {
			_, err := r.Reconcile(ctx, reconcile.Request{})
			done <- err
		}()
		synctest.Wait()
		assert.Zero(t, calls)
		factory.Start(ctx.Done())
		assert.NoError(t, <-done)
		assert.Equal(t, 1, calls)
	})
}
