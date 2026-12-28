package utils

import (
	"context"
	"crypto/tls"
	"fmt"
	"slices"
	"time"

	"k8s.io/client-go/kubernetes"
	"k8s.io/klog/v2"

	sdktls "open-cluster-management.io/sdk-go/pkg/tls"
)

// StartProxyConfigWatcher returns the initial TLS profile and drains the
// proxy once all inputs for a replacement have passed validation.
func StartProxyConfigWatcher(
	ctx context.Context,
	cancel context.CancelFunc,
	client kubernetes.Interface,
	namespace string,
	filesChanged func() (bool, error),
	validate func() (FileSnapshot, error),
) (*tls.Config, error) {
	updates := make(chan struct{}, 1)
	initial, err := sdktls.StartTLSConfigMapWatcher(ctx, client, namespace, func() {
		select {
		case updates <- struct{}{}:
		default:
		}
	})
	if err != nil {
		return nil, fmt.Errorf("failed to start TLS ConfigMap watcher: %w", err)
	}
	klog.Infof("TLS config loaded: minVersion=%s, ciphersuites=%s, groups=%s", sdktls.VersionToString(initial.MinVersion),
		sdktls.CipherSuitesToString(initial.CipherSuites), sdktls.GroupsToString(initial.Groups))

	watcher := proxyConfigWatcher{
		client:       client,
		namespace:    namespace,
		initial:      initial,
		filesChanged: filesChanged,
		validate:     validate,
	}
	go watcher.run(ctx, cancel, updates)
	return &tls.Config{
		MinVersion:       initial.MinVersion,
		CipherSuites:     initial.CipherSuites,
		CurvePreferences: initial.Groups,
	}, nil
}

type proxyConfigWatcher struct {
	client       kubernetes.Interface
	namespace    string
	initial      *sdktls.TLSConfig
	filesChanged func() (bool, error)
	validate     func() (FileSnapshot, error)
}

func (w *proxyConfigWatcher) run(ctx context.Context, cancel context.CancelFunc, updates <-chan struct{}) {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	profilePending := false
	for {
		select {
		case <-ctx.Done():
			return
		case <-updates:
			profilePending = true
		case <-ticker.C:
		}

		restart, err := w.shouldRestart(ctx, profilePending)
		if err != nil {
			klog.Warningf("Cannot load updated proxy configuration: %v", err)
			continue
		}
		profilePending = false
		if restart {
			klog.Info("Proxy configuration changed, shutting down gracefully for restart")
			cancel()
			return
		}
	}
}

func (w *proxyConfigWatcher) shouldRestart(ctx context.Context, profileUpdated bool) (bool, error) {
	changed, err := w.filesChanged()
	if err != nil || (!changed && !profileUpdated) {
		return false, err
	}

	profile, err := w.loadTLSProfile(ctx)
	if err != nil {
		return false, err
	}
	profileChanged := !sameTLSProfile(profile, w.initial)
	if !changed && !profileChanged {
		return false, nil
	}
	files, err := w.validate()
	if err != nil {
		return false, err
	}

	// A second projection can replace a valid candidate during validation.
	// Confirm the candidate is still current before draining.
	current, err := w.loadTLSProfile(ctx)
	if err != nil {
		return false, err
	}
	if !sameTLSProfile(profile, current) {
		return false, fmt.Errorf("TLS profile changed during validation")
	}
	if !profileChanged {
		// A file can revert between detecting the change and loading it.
		if changed, err := w.filesChanged(); err != nil || !changed {
			return false, err
		}
	}
	changed, err = files.Changed()
	if err != nil {
		return false, err
	}
	if changed {
		return false, fmt.Errorf("proxy files changed during validation")
	}
	return true, nil
}

func (w *proxyConfigWatcher) loadTLSProfile(ctx context.Context) (*sdktls.TLSConfig, error) {
	profile, err := sdktls.LoadTLSConfigFromConfigMap(ctx, w.client, w.namespace)
	if err != nil {
		return nil, err
	}
	if profile == nil {
		return sdktls.GetDefaultTLSConfig(), nil
	}
	return profile, nil
}

func sameTLSProfile(a, b *sdktls.TLSConfig) bool {
	return a.MinVersion == b.MinVersion && slices.Equal(a.CipherSuites, b.CipherSuites) && slices.Equal(a.Groups, b.Groups)
}
