package utils

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"time"

	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/klog/v2"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/healthz"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// AfterSecretSync keeps a slow initial Secret LIST out of the controller
// startup timeout. Rotation must not mistake an empty cache for missing Secrets.
func AfterSecretSync(secrets cache.Informer, next reconcile.Reconciler) reconcile.Reconciler {
	synced := secrets.HasSyncedChecker().Done()
	return reconcile.Func(func(ctx context.Context, req reconcile.Request) (reconcile.Result, error) {
		select {
		case <-synced:
			return next.Reconcile(ctx, req)
		case <-ctx.Done():
			return reconcile.Result{}, ctx.Err()
		}
	})
}

// ControllerReadiness waits only for the watched types and the separate Secret informer.
type ControllerReadiness struct {
	Cache         cache.Cache
	Watched       []client.Object
	SecretsSynced func() bool

	watchesSynced atomic.Bool
}

// NeedLeaderElection allows standby replicas to sync their caches.
func (*ControllerReadiness) NeedLeaderElection() bool { return false }

// Start runs after the manager starts its cache. GetInformer then waits for
// initial sync with a cancellable context, so shutdown can interrupt a slow LIST.
func (r *ControllerReadiness) Start(ctx context.Context) error {
	for _, obj := range r.Watched {
		// Match source.Kind's retries so a discovery failure keeps the replica
		// unready without stopping the manager.
		err := wait.PollUntilContextCancel(ctx, 10*time.Second, true, func(ctx context.Context) (bool, error) {
			_, err := r.Cache.GetInformer(ctx, obj)
			if err != nil && ctx.Err() == nil {
				klog.FromContext(ctx).Error(err, "Failed to get informer, retrying", "type", fmt.Sprintf("%T", obj))
			}
			return err == nil, nil
		})
		if err != nil {
			return nil // Only cancellation interrupts the poll.
		}
	}
	r.watchesSynced.Store(true)
	<-ctx.Done()
	return nil
}

func (r *ControllerReadiness) Check(ctx context.Context) healthz.Checker {
	return func(*http.Request) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !r.watchesSynced.Load() || !r.SecretsSynced() {
			return errors.New("waiting for initial cache sync")
		}
		return nil
	}
}
