package serviceproxy

import (
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	authenticationv1 "k8s.io/api/authentication/v1"
	"k8s.io/apiserver/pkg/authentication/user"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	certutil "k8s.io/client-go/util/cert"
)

func TestHubAuthProviderFactoryFlags(t *testing.T) {
	factory := newHubAuthProviderFactory()
	s := &serviceProxy{authProviderFactories: []authProviderFactory{factory}}
	cmd := &cobra.Command{}
	s.AddFlags(cmd)

	if !factory.enabled() {
		t.Fatal("hub provider should be enabled by default")
	}
	if err := cmd.ParseFlags([]string{
		"--enable-impersonation=false",
		"--hub-kubeconfig=/var/run/secrets/hub/kubeconfig",
	}); err != nil {
		t.Fatalf("unexpected flag parsing error: %v", err)
	}
	if factory.enabled() {
		t.Fatal("hub provider should be disabled by --enable-impersonation=false")
	}
	if got := factory.configFiles(); len(got) != 0 {
		t.Fatalf("disabled provider config files = %v, want none", got)
	}

	factory.enableImpersonation = true
	if got, want := factory.configFiles(), []string{"/var/run/secrets/hub/kubeconfig"}; !slices.Equal(got, want) {
		t.Fatalf("config files = %v, want %v", got, want)
	}
}

func TestHubConfigValidationBeforeRestart(t *testing.T) {
	cert, key, err := certutil.GenerateSelfSignedCertKey("hub.example.com", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, otherKey, err := certutil.GenerateSelfSignedCertKey("other.example.com", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	path := writeTestHubKubeConfig(t)
	dir := filepath.Dir(path)
	original, err := clientcmd.LoadFromFile(path)
	if err != nil {
		t.Fatal(err)
	}
	write := func(t *testing.T, name string, data []byte) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, data, 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	root := write(t, "root.crt", newTestCAPEM(t))
	s := newServiceProxy()
	s.cert, s.key = write(t, "server.crt", cert), write(t, "server.key", key)
	factory := &hubAuthProviderFactory{enableImpersonation: true, kubeConfig: path}
	s.authProviderFactories = []authProviderFactory{factory}

	t.Run("invalid server", func(t *testing.T) {
		config := original.DeepCopy()
		config.Clusters["hub"].Server = "https://hub.example.com:bad"
		assert.NoError(t, clientcmd.WriteToFile(*config, path))
		_, err := s.validateConfig(root)
		assert.Error(t, err)
		_, err = factory.build(t.Context(), s.authProviderDependencies())
		assert.Error(t, err)
		factory.enableImpersonation = false
		t.Cleanup(func() { factory.enableImpersonation = true })
		_, err = s.validateConfig(root)
		assert.NoError(t, err)
	})

	t.Run("embedded client certificate", func(t *testing.T) {
		config := original.DeepCopy()
		auth := &clientcmdapi.AuthInfo{ClientCertificateData: cert, ClientKeyData: otherKey}
		config.AuthInfos["hub"] = auth
		assert.NoError(t, clientcmd.WriteToFile(*config, path))
		_, err := s.validateConfig(root)
		assert.ErrorContains(t, err, "private key does not match")
		auth.ClientKeyData = key
		assert.NoError(t, clientcmd.WriteToFile(*config, path))
		_, err = s.validateConfig(root)
		assert.NoError(t, err)
	})

	t.Run("relative file references rotate without triggering a restart", func(t *testing.T) {
		config := original.DeepCopy()
		config.AuthInfos["hub"] = &clientcmdapi.AuthInfo{ClientCertificate: "tls.crt", ClientKey: "tls.key"}
		config.Clusters["hub"].CertificateAuthority = "ca.crt"
		assert.NoError(t, clientcmd.WriteToFile(*config, path))
		ca := newTestCAPEM(t)
		write(t, "ca.crt", ca)
		write(t, "tls.crt", cert)
		write(t, "tls.key", otherKey)
		initial, err := s.snapshotConfig(root)
		assert.NoError(t, err)
		_, err = s.validateConfig(root)
		assert.ErrorContains(t, err, "private key does not match")
		write(t, "tls.key", key)
		files, err := s.validateConfig(root)
		assert.NoError(t, err)

		for name, data := range map[string][]byte{"tls.crt": cert, "tls.key": key, "ca.crt": ca} {
			write(t, name, []byte("rotated"))
			changed, err := files.Changed()
			assert.NoError(t, err)
			assert.True(t, changed, "missed change to %s during validation", name)
			changed, err = initial.Changed()
			assert.NoError(t, err)
			assert.False(t, changed, "%s alone should not trigger a restart", name)
			write(t, name, data)
		}
	})
}

func TestHubAuthProviderApplyIdentity_RegularUser(t *testing.T) {
	s := &serviceProxy{
		getImpersonateTokenFunc: func() (string, error) {
			return "fake-sa-token", nil
		},
	}
	ctx := t.Context()
	req, _ := http.NewRequestWithContext(ctx, "GET", "https://example.com/api", nil)

	hubUser := &user.DefaultInfo{
		Name:   "admin@example.com",
		Groups: []string{"system:authenticated", "admins"},
	}

	provider := &hubAuthProvider{impersonateUser: s.impersonateUser}
	if err := provider.ApplyIdentity(ctx, req, hubUser); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// Regular user should NOT get cluster:hub: prefix
	if req.Header.Get("Impersonate-User") != "admin@example.com" {
		t.Fatalf("expected impersonate user 'admin@example.com', got '%s'", req.Header.Get("Impersonate-User"))
	}

	groups := req.Header.Values("Impersonate-Group")
	if len(groups) != 2 {
		t.Fatalf("expected 2 impersonate groups, got %d: %v", len(groups), groups)
	}
}

func TestHubAuthProviderApplyIdentity_ServiceAccount(t *testing.T) {
	s := &serviceProxy{
		getImpersonateTokenFunc: func() (string, error) {
			return "fake-sa-token", nil
		},
	}
	ctx := t.Context()
	req, _ := http.NewRequestWithContext(ctx, "GET", "https://example.com/api", nil)

	hubUser := &user.DefaultInfo{
		Name:   "system:serviceaccount:proxy-test:proxy-bench",
		Groups: []string{"system:serviceaccounts", "system:authenticated"},
	}

	provider := &hubAuthProvider{impersonateUser: s.impersonateUser}
	if err := provider.ApplyIdentity(ctx, req, hubUser); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	expected := "cluster:hub:system:serviceaccount:proxy-test:proxy-bench"
	if req.Header.Get("Impersonate-User") != expected {
		t.Fatalf("expected impersonate user '%s', got '%s'", expected, req.Header.Get("Impersonate-User"))
	}
}

func TestHubAuthProviderApplyIdentity_IgnoresClientInjectedImpersonationHeaders(t *testing.T) {
	s := &serviceProxy{
		getImpersonateTokenFunc: func() (string, error) {
			return "fake-sa-token", nil
		},
	}
	ctx := t.Context()
	req, _ := http.NewRequestWithContext(ctx, "GET", "https://example.com/api", nil)
	req.Header.Set("Authorization", "Bearer original-token")
	req.Header.Set("X-Unrelated", "keep-me")
	req.Header.Set(authenticationv1.ImpersonateUserHeader, "system:admin")
	req.Header.Add(authenticationv1.ImpersonateGroupHeader, "system:masters")
	req.Header.Set(authenticationv1.ImpersonateUIDHeader, "escalated-uid")
	req.Header.Set(authenticationv1.ImpersonateUserExtraHeaderPrefix+"scopes.authorization.openshift.io", "user:full")
	req.Header["IMPERSONATE-FUTURE"] = []string{"future-value"}

	hubUser := &user.DefaultInfo{
		Name:   "admin@example.com",
		Groups: []string{"system:authenticated"},
	}
	provider := &hubAuthProvider{impersonateUser: s.impersonateUser}
	if err := provider.ApplyIdentity(ctx, req, hubUser); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	if got := req.Header.Get(authenticationv1.ImpersonateUserHeader); got != "admin@example.com" {
		t.Fatalf("expected authenticated user, got %q", got)
	}
	groups := req.Header.Values(authenticationv1.ImpersonateGroupHeader)
	if len(groups) != 1 || groups[0] != "system:authenticated" {
		t.Fatalf("expected only authenticated group after applying hub identity, got %v", groups)
	}
	if got := req.Header.Get(authenticationv1.ImpersonateUIDHeader); got != "" {
		t.Fatalf("expected client-supplied UID to be removed, got %q", got)
	}
	if got := req.Header.Get(authenticationv1.ImpersonateUserExtraHeaderPrefix + "scopes.authorization.openshift.io"); got != "" {
		t.Fatalf("expected client-supplied extra to be removed, got %q", got)
	}
	if _, found := req.Header["IMPERSONATE-FUTURE"]; found {
		t.Fatal("expected future impersonation header to be removed")
	}
	if got := req.Header.Get("Authorization"); got != "Bearer fake-sa-token" {
		t.Fatalf("expected service account authorization token, got %q", got)
	}
	if got := req.Header.Get("X-Unrelated"); got != "keep-me" {
		t.Fatalf("expected unrelated header to be preserved, got %q", got)
	}
}
