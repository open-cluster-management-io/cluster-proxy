package utils

import (
	"context"
	"crypto/tls"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
	certutil "k8s.io/client-go/util/cert"

	sdktls "open-cluster-management.io/sdk-go/pkg/tls"
)

func tlsProfile(version string) *corev1.ConfigMap {
	return &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{Namespace: "test", Name: sdktls.ConfigMapName},
		Data:       map[string]string{sdktls.ConfigMapKeyMinVersion: version},
	}
}

func TestRestartRequiresStableCredentials(t *testing.T) {
	certA, keyA, err := certutil.GenerateSelfSignedCertKey("a.example.org", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	certB, keyB, err := certutil.GenerateSelfSignedCertKey("b.example.org", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	certC, keyC, err := certutil.GenerateSelfSignedCertKey("c.example.org", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name                string
		cert, key           []byte
		afterCert, afterKey []byte
		removeKey           bool
		wantRestart         bool
	}{
		{name: "unchanged", cert: certA, key: keyA},
		{name: "incomplete", cert: certB, key: keyA},
		{name: "key replaced", cert: certB, key: keyB, afterKey: keyA},
		{name: "key removed", cert: certB, key: keyB, removeKey: true},
		{name: "reverted", cert: certB, key: keyB, afterCert: certA, afterKey: keyA},
		{name: "another valid pair", cert: certB, key: keyB, afterCert: certC, afterKey: keyC},
		{name: "stable replacement", cert: certB, key: keyB, wantRestart: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			cert, key := filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key")
			write := func(path string, data []byte) {
				t.Helper()
				if err := os.WriteFile(path, data, 0600); err != nil {
					t.Fatal(err)
				}
			}
			write(cert, certA)
			write(key, keyA)
			initial, err := SnapshotProxyFiles(cert, key)
			if err != nil {
				t.Fatal(err)
			}
			client := fake.NewSimpleClientset()
			watcher := proxyConfigWatcher{
				client:       client,
				namespace:    "test",
				initial:      sdktls.GetDefaultTLSConfig(),
				filesChanged: initial.Changed,
				validate: func() (FileSnapshot, error) {
					files, err := SnapshotProxyFiles(cert, key)
					if err != nil {
						return nil, err
					}
					if tc.afterCert != nil {
						write(cert, tc.afterCert)
					}
					if tc.afterKey != nil {
						write(key, tc.afterKey)
					}
					if tc.removeKey {
						assert.NoError(t, os.Remove(key))
					}
					return files, nil
				},
			}
			write(cert, tc.cert)
			write(key, tc.key)
			restart, err := watcher.shouldRestart(t.Context(), false)
			assert.Equal(t, tc.wantRestart, restart, "validation error: %v", err)
			if tc.wantRestart {
				assert.NoError(t, err)
			}
		})
	}
}

func TestTLSProfileRetryAfterReadErrorAndIncompleteCredentials(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		client := fake.NewSimpleClientset(tlsProfile("VersionTLS13"))
		first := true
		client.PrependReactor("get", "configmaps", func(ktesting.Action) (bool, runtime.Object, error) {
			if first {
				first = false
				return true, nil, errors.New("temporarily unavailable")
			}
			return false, nil, nil
		})
		incomplete := true
		watcher := proxyConfigWatcher{
			client:       client,
			namespace:    "test",
			initial:      sdktls.GetDefaultTLSConfig(),
			filesChanged: FileSnapshot{}.Changed,
			validate: func() (FileSnapshot, error) {
				if incomplete {
					incomplete = false
					return nil, errors.New("incomplete credentials")
				}
				return FileSnapshot{}, nil
			},
		}
		updates := make(chan struct{}, 1)
		go watcher.run(ctx, cancel, updates)
		time.Sleep(10 * time.Second)
		synctest.Wait()
		assert.Empty(t, client.Actions(), "unchanged files triggered a ConfigMap GET")
		updates <- struct{}{}
		synctest.Wait()
		if ctx.Err() != nil || first {
			t.Fatal("expected a failed GET without drain")
		}
		time.Sleep(10 * time.Second)
		synctest.Wait()
		if ctx.Err() != nil {
			t.Fatal("drained with incomplete credentials")
		}
		time.Sleep(10 * time.Second)
		synctest.Wait()
		if ctx.Err() == nil {
			t.Fatal("did not retry after credentials were repaired")
		}
	})
}

func TestOverlappingFileAndProfileUpdatesDrainOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		updates := make(chan struct{}, 1)
		watcher := proxyConfigWatcher{
			client:       fake.NewSimpleClientset(tlsProfile("VersionTLS13")),
			namespace:    "test",
			initial:      sdktls.GetDefaultTLSConfig(),
			filesChanged: func() (bool, error) { return true, nil },
			validate: func() (FileSnapshot, error) {
				updates <- struct{}{}
				return FileSnapshot{}, nil
			},
		}
		drains := 0
		go watcher.run(ctx, func() {
			drains++
			cancel()
		}, updates)
		time.Sleep(10 * time.Second)
		synctest.Wait()
		assert.Equal(t, 1, drains)
	})
}

func TestTLSProfileMustBeValidAndStable(t *testing.T) {
	client := fake.NewSimpleClientset(tlsProfile("invalid"))
	profiles := client.CoreV1().ConfigMaps("test")
	update := func(version string) {
		t.Helper()
		if _, err := profiles.Update(t.Context(), tlsProfile(version), metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
	}
	watcher := proxyConfigWatcher{
		client:       client,
		namespace:    "test",
		initial:      sdktls.GetDefaultTLSConfig(),
		filesChanged: FileSnapshot{}.Changed,
		validate: func() (FileSnapshot, error) {
			update("VersionTLS12")
			return FileSnapshot{}, nil
		},
	}
	if restart, err := watcher.shouldRestart(t.Context(), true); restart || err == nil {
		t.Fatalf("invalid TLS profile: restart=%v, err=%v", restart, err)
	}
	update("TLSv1.2")
	if restart, err := watcher.shouldRestart(t.Context(), true); restart || err != nil {
		t.Fatalf("equivalent TLS profile: restart=%v, err=%v", restart, err)
	}
	update("VersionTLS13")
	if restart, err := watcher.shouldRestart(t.Context(), true); restart || err == nil {
		t.Fatalf("profile replaced during validation: restart=%v, err=%v", restart, err)
	}
}

func TestTLSProfileDeletionRestoresDefaults(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	client := fake.NewSimpleClientset(tlsProfile("VersionTLS13"))
	cfg, err := StartProxyConfigWatcher(ctx, cancel, client, "test", FileSnapshot{}.Changed,
		func() (FileSnapshot, error) { return FileSnapshot{}, nil })
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MinVersion != tls.VersionTLS13 {
		t.Fatal("expected custom startup TLS version")
	}
	if err := client.CoreV1().ConfigMaps("test").Delete(ctx, sdktls.ConfigMapName, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("deleting a custom TLS profile did not trigger drain")
	}
}
