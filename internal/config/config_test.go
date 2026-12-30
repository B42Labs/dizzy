package config

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/gophercloud/gophercloud/v2"
	"github.com/gophercloud/gophercloud/v2/openstack/networking/v2/networks"
	"github.com/gophercloud/gophercloud/v2/openstack/placement/v1/resourceclasses"
)

// TestNewNetworkClient_Errors exercises the failure paths that do not require a
// reachable cloud: an unresolvable cloud name and a missing clouds.yaml. Both
// must surface a wrapped error rather than a nil client.
func TestNewNetworkClient_Errors(t *testing.T) {
	tests := []struct {
		name        string
		cloudName   string
		osCloud     string
		configFile  string
		wantErrPart string
	}{
		{
			name:        "empty cloud name and no OS_CLOUD",
			cloudName:   "",
			osCloud:     "",
			wantErrPart: "parsing clouds.yaml",
		},
		{
			name:        "clouds.yaml file not found",
			cloudName:   "does-not-exist",
			configFile:  "/nonexistent/path/clouds.yaml",
			wantErrPart: "parsing clouds.yaml",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("OS_CLOUD", tc.osCloud)
			t.Setenv("OS_CLIENT_CONFIG_FILE", tc.configFile)

			client, err := NewNetworkClient(t.Context(), tc.cloudName)
			if err == nil {
				t.Fatalf("expected an error, got nil (client=%v)", client)
			}
			if client != nil {
				t.Errorf("expected nil client on error, got %v", client)
			}
			if !strings.Contains(err.Error(), tc.wantErrPart) {
				t.Errorf("error %q does not contain %q", err.Error(), tc.wantErrPart)
			}
		})
	}
}

// TestNewBlockStorageClient_Errors mirrors TestNewNetworkClient_Errors for the
// Cinder client: both failure paths that need no reachable cloud must surface a
// wrapped error rather than a nil client.
func TestNewBlockStorageClient_Errors(t *testing.T) {
	tests := []struct {
		name        string
		cloudName   string
		osCloud     string
		configFile  string
		wantErrPart string
	}{
		{
			name:        "empty cloud name and no OS_CLOUD",
			cloudName:   "",
			osCloud:     "",
			wantErrPart: "parsing clouds.yaml",
		},
		{
			name:        "clouds.yaml file not found",
			cloudName:   "does-not-exist",
			configFile:  "/nonexistent/path/clouds.yaml",
			wantErrPart: "parsing clouds.yaml",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("OS_CLOUD", tc.osCloud)
			t.Setenv("OS_CLIENT_CONFIG_FILE", tc.configFile)

			client, err := NewBlockStorageClient(t.Context(), tc.cloudName)
			if err == nil {
				t.Fatalf("expected an error, got nil (client=%v)", client)
			}
			if client != nil {
				t.Errorf("expected nil client on error, got %v", client)
			}
			if !strings.Contains(err.Error(), tc.wantErrPart) {
				t.Errorf("error %q does not contain %q", err.Error(), tc.wantErrPart)
			}
		})
	}
}

// TestNewIdentityClient_Errors mirrors the sibling client tests for the Keystone
// client: both failure paths that need no reachable cloud must surface a wrapped
// error rather than a nil client.
func TestNewIdentityClient_Errors(t *testing.T) {
	tests := []struct {
		name        string
		cloudName   string
		osCloud     string
		configFile  string
		wantErrPart string
	}{
		{
			name:        "empty cloud name and no OS_CLOUD",
			cloudName:   "",
			osCloud:     "",
			wantErrPart: "parsing clouds.yaml",
		},
		{
			name:        "clouds.yaml file not found",
			cloudName:   "does-not-exist",
			configFile:  "/nonexistent/path/clouds.yaml",
			wantErrPart: "parsing clouds.yaml",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("OS_CLOUD", tc.osCloud)
			t.Setenv("OS_CLIENT_CONFIG_FILE", tc.configFile)

			client, err := NewIdentityClient(t.Context(), tc.cloudName)
			if err == nil {
				t.Fatalf("expected an error, got nil (client=%v)", client)
			}
			if client != nil {
				t.Errorf("expected nil client on error, got %v", client)
			}
			if !strings.Contains(err.Error(), tc.wantErrPart) {
				t.Errorf("error %q does not contain %q", err.Error(), tc.wantErrPart)
			}
		})
	}
}

// TestNewIdentityStack_Errors runs the cases of TestNewIdentityClient_Errors
// against NewIdentityStack: both failure paths surface the wrapped parse error
// and no stack, and NewIdentityClient, which delegates to it, returns the same
// error for the same input.
func TestNewIdentityStack_Errors(t *testing.T) {
	tests := []struct {
		name       string
		cloudName  string
		osCloud    string
		configFile string
	}{
		{
			name:      "empty cloud name and no OS_CLOUD",
			cloudName: "",
			osCloud:   "",
		},
		{
			name:       "clouds.yaml file not found",
			cloudName:  "does-not-exist",
			configFile: "/nonexistent/path/clouds.yaml",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("OS_CLOUD", tc.osCloud)
			t.Setenv("OS_CLIENT_CONFIG_FILE", tc.configFile)

			stack, err := NewIdentityStack(t.Context(), tc.cloudName)
			if err == nil {
				t.Fatalf("expected an error, got nil (stack=%v)", stack)
			}
			if stack != nil {
				t.Errorf("expected nil stack on error, got %v", stack)
			}
			if !strings.HasPrefix(err.Error(), "parsing clouds.yaml:") {
				t.Errorf("error %q does not start with %q", err.Error(), "parsing clouds.yaml:")
			}

			_, clientErr := NewIdentityClient(t.Context(), tc.cloudName)
			if clientErr == nil || clientErr.Error() != err.Error() {
				t.Errorf("NewIdentityClient error = %v, want the NewIdentityStack error %q", clientErr, err)
			}
		})
	}
}

// TestNewIdentityStackKeepsEndpointOpts asserts the stack carries the region
// and interface of the clouds.yaml entry, with no service type set, next to an
// identity client that re-authenticates like every other constructor's.
func TestNewIdentityStackKeepsEndpointOpts(t *testing.T) {
	fc := newFakeCloud(t)
	// The environment overrides the entry's region and interface, so neither
	// may leak in from the shell running the test.
	t.Setenv("OS_REGION_NAME", "")
	t.Setenv("OS_INTERFACE", "")
	writeCloudsWith(t, "region_name: RegionOne\ninterface: public\n", credentialAuth(fc.authURL()))

	stack, err := NewIdentityStack(t.Context(), "fake")
	if err != nil {
		t.Fatalf("NewIdentityStack: %v", err)
	}
	want := gophercloud.EndpointOpts{Region: "RegionOne", Availability: gophercloud.AvailabilityPublic}
	if eo := stack.EndpointOpts; eo.Region != want.Region || eo.Availability != want.Availability || eo.Type != "" || len(eo.Aliases) != 0 {
		t.Errorf("EndpointOpts = %+v, want %+v", eo, want)
	}
	if want := fc.srv.URL + "/identity/v3/"; stack.Identity.Endpoint != want {
		t.Errorf("identity endpoint = %q, want %q", stack.Identity.Endpoint, want)
	}
	if stack.Identity.ReauthFunc == nil {
		t.Error("NewIdentityStack built a provider client that never re-authenticates")
	}
}

// unauthorizedBody is the body Keystone and the services answer a 401 with.
const unauthorizedBody = `{"error":{"code":401,"title":"Unauthorized","message":"The request you have made requires authentication."}}`

// writeClouds points clouds.yaml discovery at a file whose only cloud, fake,
// carries the auth block entry, given as unindented "key: value" lines.
func writeClouds(t *testing.T, entry string) {
	t.Helper()
	writeCloudsWith(t, "", entry)
}

// writeCloudsWith is writeClouds with the cloud-level settings of fake, such
// as region_name, written above its auth block, given as unindented
// "key: value" lines too.
func writeCloudsWith(t *testing.T, settings, entry string) {
	t.Helper()
	var b strings.Builder
	b.WriteString("clouds:\n  fake:\n")
	for line := range strings.Lines(settings) {
		b.WriteString("    " + strings.TrimSuffix(line, "\n") + "\n")
	}
	b.WriteString("    auth:\n")
	for line := range strings.Lines(entry) {
		b.WriteString("      " + strings.TrimSuffix(line, "\n") + "\n")
	}
	writeCloudsYAML(t, b.String())
}

// writeCloudsYAML points clouds.yaml discovery at a file holding doc, a whole
// clouds.yaml document, in a directory of its own, and returns the directory,
// where a test may put a secure.yaml next to it.
func writeCloudsYAML(t *testing.T, doc string) string {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "clouds.yaml")
	if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
		t.Fatalf("writing clouds.yaml: %v", err)
	}
	t.Setenv("OS_CLOUD", "")
	t.Setenv("OS_CLIENT_CONFIG_FILE", path)
	return dir
}

// credentialAuth is a username-and-password auth block for authURL. It names no
// region, so the endpoint matcher accepts the fake's single region.
func credentialAuth(authURL string) string {
	return "auth_url: " + authURL + "\n" +
		"username: u\npassword: p\nproject_name: p\nuser_domain_name: Default\nproject_domain_name: Default\n"
}

// fakeCloud is a Keystone whose catalog points every service at the server
// itself, with a Neutron network list the test answers through networks. The
// endpoints carry their major version, so the client skips discovery and appends
// no version. The key-manager endpoint carries no version, as Barbican's catalog
// URL does not, so the fake also answers its version document, and the
// key-manager client appends v1 to it. The load-balancer endpoint carries no
// version either, as Octavia's catalog URL does not, so the fake answers
// Octavia's version document as well, and the load-balancer client appends v2.0
// to it. The dns endpoint is the same case for Designate, and the dns client
// appends v2 to it. The placement endpoint carries no version, as Placement's
// catalog URL does not, and Placement serves its resources below that URL, so
// the placement client appends nothing.
type fakeCloud struct {
	srv *httptest.Server

	// maxTokens, when above zero, is the number of token requests Keystone
	// grants; every later one answers 401.
	maxTokens int
	// networks decides the status and body of the network list for the
	// X-Auth-Token the request carries. A test that lists sets it first.
	networks func(token string) (status int, body string)

	mu            sync.Mutex
	tokenPosts    int
	networkTokens []string
	// placementHeaders lists the OpenStack-API-Version header of every request
	// below the placement endpoint, in order, "" for a request without one.
	placementHeaders []string
}

// newFakeCloud starts a fakeCloud. Its k-th granted token is "tok-<k>", and a
// GET of a token echoes the X-Subject-Token it is asked about, which answers a
// clouds.yaml entry that authenticates with a pre-issued token.
func newFakeCloud(t *testing.T) *fakeCloud {
	t.Helper()
	fc := &fakeCloud{}
	mux := http.NewServeMux()
	fc.srv = httptest.NewServer(mux)
	t.Cleanup(fc.srv.Close)

	var catalog []string
	for _, svc := range [][2]string{{"compute", "v2.1"}, {"network", "v2.0"}, {"block-storage", "v3"}, {"image", "v2"}, {"identity", "v3"}} {
		catalog = append(catalog, fmt.Sprintf(`{"type":%q,"endpoints":[{"interface":"public","region":"RegionOne","url":%q}]}`,
			svc[0], fc.srv.URL+"/"+svc[0]+"/"+svc[1]+"/"))
	}
	catalog = append(catalog, fmt.Sprintf(`{"type":"key-manager","endpoints":[{"interface":"public","region":"RegionOne","url":%q}]}`,
		fc.srv.URL+"/key-manager/"))
	catalog = append(catalog, fmt.Sprintf(`{"type":"load-balancer","endpoints":[{"interface":"public","region":"RegionOne","url":%q}]}`,
		fc.srv.URL+"/load-balancer/"))
	catalog = append(catalog, fmt.Sprintf(`{"type":"dns","endpoints":[{"interface":"public","region":"RegionOne","url":%q}]}`,
		fc.srv.URL+"/dns/"))
	catalog = append(catalog, fmt.Sprintf(`{"type":"placement","endpoints":[{"interface":"public","region":"RegionOne","url":%q}]}`,
		fc.srv.URL+"/placement/"))
	token := `{"token":{"expires_at":"2030-01-01T00:00:00Z","project":{"id":"pid"},` +
		`"user":{"id":"uid","name":"token-user","domain":{"id":"did","name":"Users"}},` +
		`"catalog":[` + strings.Join(catalog, ",") + `]}}`

	mux.HandleFunc("POST /v3/auth/tokens", func(w http.ResponseWriter, _ *http.Request) {
		fc.mu.Lock()
		fc.tokenPosts++
		k := fc.tokenPosts
		fc.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if fc.maxTokens > 0 && k > fc.maxTokens {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = fmt.Fprint(w, unauthorizedBody)
			return
		}
		w.Header().Set("X-Subject-Token", fmt.Sprintf("tok-%d", k))
		w.WriteHeader(http.StatusCreated)
		_, _ = fmt.Fprint(w, token)
	})
	mux.HandleFunc("GET /v3/auth/tokens", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Subject-Token", r.Header.Get("X-Subject-Token"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, token)
	})
	// Barbican answers its unversioned root with 300 and a versions document
	// whose entries sit under "values".
	mux.HandleFunc("GET /key-manager/{$}", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusMultipleChoices)
		_, _ = fmt.Fprint(w, `{"versions":{"values":[{"id":"v1","status":"stable"}]}}`)
	})
	// Octavia answers its unversioned root with 200 and a flat list of its v2
	// minor versions, the newest marked CURRENT.
	mux.HandleFunc("GET /load-balancer/{$}", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"versions":[{"id":"v2.0","status":"SUPPORTED"},{"id":"v2.27","status":"CURRENT"}]}`)
	})
	// Designate answers its unversioned root the same way.
	mux.HandleFunc("GET /dns/{$}", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"versions":[{"id":"v2","status":"SUPPORTED"},{"id":"v2.4","status":"CURRENT"}]}`)
	})
	// Placement answers its root with its only major version and the
	// microversion range it supports.
	mux.HandleFunc("GET /placement/{$}", func(w http.ResponseWriter, r *http.Request) {
		fc.mu.Lock()
		fc.placementHeaders = append(fc.placementHeaders, r.Header.Get("OpenStack-API-Version"))
		fc.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"versions":[{"id":"v1.0","max_version":"1.39","min_version":"1.0","status":"CURRENT","links":[{"rel":"self","href":""}]}]}`)
	})
	mux.HandleFunc("GET /placement/resource_classes", func(w http.ResponseWriter, r *http.Request) {
		fc.mu.Lock()
		fc.placementHeaders = append(fc.placementHeaders, r.Header.Get("OpenStack-API-Version"))
		fc.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"resource_classes":[]}`)
	})
	mux.HandleFunc("GET /network/v2.0/networks", func(w http.ResponseWriter, r *http.Request) {
		tok := r.Header.Get("X-Auth-Token")
		fc.mu.Lock()
		fc.networkTokens = append(fc.networkTokens, tok)
		fc.mu.Unlock()
		status, body := fc.networks(tok)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = fmt.Fprint(w, body)
	})
	return fc
}

// authURL is the fake's versioned identity endpoint, so the client skips
// version discovery.
func (fc *fakeCloud) authURL() string { return fc.srv.URL + "/v3" }

// tokenCount is the number of token requests Keystone received.
func (fc *fakeCloud) tokenCount() int {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	return fc.tokenPosts
}

// seenTokens lists the X-Auth-Token of every network list, in order.
func (fc *fakeCloud) seenTokens() []string {
	fc.mu.Lock()
	defer fc.mu.Unlock()
	return slices.Clone(fc.networkTokens)
}

// networkClient authenticates a Neutron client against fc with credentials.
func networkClient(t *testing.T, fc *fakeCloud) *gophercloud.ServiceClient {
	t.Helper()
	writeClouds(t, credentialAuth(fc.authURL()))
	client, err := NewNetworkClient(t.Context(), "fake")
	if err != nil {
		t.Fatalf("NewNetworkClient: %v", err)
	}
	return client
}

// listNetworks lists every network through client.
func listNetworks(ctx context.Context, client *gophercloud.ServiceClient) error {
	_, err := networks.List(client, networks.ListOpts{}).AllPages(ctx)
	return err
}

// TestConstructorsEnableReauth asserts every constructor builds its clients on
// a provider client that re-authenticates when a credential entry's token
// expires.
func TestConstructorsEnableReauth(t *testing.T) {
	computeClient := func(ctx context.Context, cloudName string) (*gophercloud.ServiceClient, error) {
		cs, err := NewComputeStack(ctx, cloudName)
		if err != nil {
			return nil, err
		}
		return cs.Compute, nil
	}
	loadBalancerClient := func(ctx context.Context, cloudName string) (*gophercloud.ServiceClient, error) {
		ls, err := NewLoadBalancerStack(ctx, cloudName)
		if err != nil {
			return nil, err
		}
		return ls.LoadBalancer, nil
	}
	tests := []struct {
		name  string
		build func(context.Context, string) (*gophercloud.ServiceClient, error)
	}{
		{"NewNetworkClient", NewNetworkClient},
		{"NewBlockStorageClient", NewBlockStorageClient},
		{"NewIdentityClient", NewIdentityClient},
		{"NewImageClient", NewImageClient},
		{"NewKeyManagerClient", NewKeyManagerClient},
		{"NewDNSClient", NewDNSClient},
		{"NewPlacementClient", NewPlacementClient},
		{"NewComputeStack", computeClient},
		{"NewLoadBalancerStack", loadBalancerClient},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fc := newFakeCloud(t)
			writeClouds(t, credentialAuth(fc.authURL()))

			client, err := tc.build(t.Context(), "fake")
			if err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			if client.ReauthFunc == nil {
				t.Errorf("%s built a provider client that never re-authenticates", tc.name)
			}
		})
	}
}

// TestConstructorsUseHealthCheckedTransport asserts every constructor builds
// its client on a transport with the HTTP/2 health check of NewTransport,
// and that the entry's TLS settings still reach that transport.
func TestConstructorsUseHealthCheckedTransport(t *testing.T) {
	computeClient := func(ctx context.Context, cloudName string) (*gophercloud.ServiceClient, error) {
		cs, err := NewComputeStack(ctx, cloudName)
		if err != nil {
			return nil, err
		}
		return cs.Compute, nil
	}
	loadBalancerClient := func(ctx context.Context, cloudName string) (*gophercloud.ServiceClient, error) {
		ls, err := NewLoadBalancerStack(ctx, cloudName)
		if err != nil {
			return nil, err
		}
		return ls.LoadBalancer, nil
	}
	passwordIdentityClient := func(ctx context.Context, cloudName string) (*gophercloud.ServiceClient, error) {
		id, err := NewPasswordIdentity(ctx, cloudName)
		if err != nil {
			return nil, err
		}
		return id.Identity, nil
	}
	tests := []struct {
		name  string
		build func(context.Context, string) (*gophercloud.ServiceClient, error)
	}{
		{"NewNetworkClient", NewNetworkClient},
		{"NewBlockStorageClient", NewBlockStorageClient},
		{"NewIdentityClient", NewIdentityClient},
		{"NewImageClient", NewImageClient},
		{"NewKeyManagerClient", NewKeyManagerClient},
		{"NewDNSClient", NewDNSClient},
		{"NewPlacementClient", NewPlacementClient},
		{"NewComputeStack", computeClient},
		{"NewLoadBalancerStack", loadBalancerClient},
		{"NewPasswordIdentity", passwordIdentityClient},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fc := newFakeCloud(t)
			writeCloudsWith(t, "verify: false\n", credentialAuth(fc.authURL()))

			client, err := tc.build(t.Context(), "fake")
			if err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			tr, ok := client.HTTPClient.Transport.(*http.Transport)
			if !ok {
				t.Fatalf("%s: transport = %T, want *http.Transport", tc.name, client.HTTPClient.Transport)
			}
			if tr.HTTP2 == nil || tr.HTTP2.SendPingTimeout != http2SendPingTimeout || tr.HTTP2.PingTimeout != http2PingTimeout {
				t.Errorf("%s: HTTP2 = %+v, want SendPingTimeout %v and PingTimeout %v",
					tc.name, tr.HTTP2, http2SendPingTimeout, http2PingTimeout)
			}
			if tr.TLSClientConfig == nil || !tr.TLSClientConfig.InsecureSkipVerify {
				t.Errorf("%s: TLSClientConfig = %+v, want verification off as the entry says", tc.name, tr.TLSClientConfig)
			}
		})
	}
}

// TestNewKeyManagerClientResolvesV1 asserts the key-manager client accepts the
// unversioned catalog URL Barbican publishes and addresses its resources below
// v1/ of it.
func TestNewKeyManagerClientResolvesV1(t *testing.T) {
	fc := newFakeCloud(t)
	writeClouds(t, credentialAuth(fc.authURL()))

	client, err := NewKeyManagerClient(t.Context(), "fake")
	if err != nil {
		t.Fatalf("NewKeyManagerClient: %v", err)
	}
	if want := fc.srv.URL + "/key-manager/"; client.Endpoint != want {
		t.Errorf("key manager endpoint = %q, want %q", client.Endpoint, want)
	}
	if got, want := client.ServiceURL("secrets"), fc.srv.URL+"/key-manager/v1/secrets"; got != want {
		t.Errorf("secrets URL = %q, want %q", got, want)
	}
}

// TestNewKeyManagerClientWithoutEndpoint asserts a cloud whose catalog offers
// no key-manager endpoint for the entry's region fails in the constructor with
// the wrapped endpoint lookup error.
func TestNewKeyManagerClientWithoutEndpoint(t *testing.T) {
	fc := newFakeCloud(t)
	t.Setenv("OS_REGION_NAME", "")
	t.Setenv("OS_INTERFACE", "")
	writeCloudsWith(t, "region_name: RegionTwo\n", credentialAuth(fc.authURL()))

	client, err := NewKeyManagerClient(t.Context(), "fake")
	if err == nil {
		t.Fatalf("NewKeyManagerClient = %v, want an error", client)
	}
	if client != nil {
		t.Errorf("expected nil client on error, got %v", client)
	}
	if !strings.HasPrefix(err.Error(), "creating key manager v1 client: ") {
		t.Errorf("error %q does not start with %q", err.Error(), "creating key manager v1 client: ")
	}
	var notFound *gophercloud.ErrEndpointNotFound
	if !errors.As(err, &notFound) {
		t.Errorf("error %v does not wrap gophercloud.ErrEndpointNotFound", err)
	}
}

// TestNewDNSClientResolvesV2 asserts the dns client accepts the unversioned
// catalog URL Designate publishes and addresses its resources below v2/ of it.
func TestNewDNSClientResolvesV2(t *testing.T) {
	fc := newFakeCloud(t)
	writeClouds(t, credentialAuth(fc.authURL()))

	client, err := NewDNSClient(t.Context(), "fake")
	if err != nil {
		t.Fatalf("NewDNSClient: %v", err)
	}
	if want := fc.srv.URL + "/dns/"; client.Endpoint != want {
		t.Errorf("dns endpoint = %q, want %q", client.Endpoint, want)
	}
	if got, want := client.ServiceURL("zones"), fc.srv.URL+"/dns/v2/zones"; got != want {
		t.Errorf("zones URL = %q, want %q", got, want)
	}
}

// TestNewDNSClientWithoutEndpoint asserts a cloud whose catalog offers no dns
// endpoint for the entry's region fails in the constructor with the wrapped
// endpoint lookup error.
func TestNewDNSClientWithoutEndpoint(t *testing.T) {
	fc := newFakeCloud(t)
	t.Setenv("OS_REGION_NAME", "")
	t.Setenv("OS_INTERFACE", "")
	writeCloudsWith(t, "region_name: RegionTwo\n", credentialAuth(fc.authURL()))

	client, err := NewDNSClient(t.Context(), "fake")
	if err == nil {
		t.Fatalf("NewDNSClient = %v, want an error", client)
	}
	if client != nil {
		t.Errorf("expected nil client on error, got %v", client)
	}
	if !strings.HasPrefix(err.Error(), "creating dns v2 client: ") {
		t.Errorf("error %q does not start with %q", err.Error(), "creating dns v2 client: ")
	}
	var notFound *gophercloud.ErrEndpointNotFound
	if !errors.As(err, &notFound) {
		t.Errorf("error %v does not wrap gophercloud.ErrEndpointNotFound", err)
	}
}

// TestNewPlacementClientPinsMicroversion asserts the placement client addresses
// its resources at the unversioned catalog URL and pins every request to 1.38,
// while the version probe of the constructor names no microversion.
func TestNewPlacementClientPinsMicroversion(t *testing.T) {
	fc := newFakeCloud(t)
	writeClouds(t, credentialAuth(fc.authURL()))

	client, err := NewPlacementClient(t.Context(), "fake")
	if err != nil {
		t.Fatalf("NewPlacementClient: %v", err)
	}
	if got, want := client.ServiceURL("resource_providers"), fc.srv.URL+"/placement/resource_providers"; got != want {
		t.Errorf("resource providers URL = %q, want %q", got, want)
	}
	if _, err := resourceclasses.List(client).AllPages(t.Context()); err != nil {
		t.Fatalf("listing resource classes: %v", err)
	}
	if want := []string{"", "placement 1.38"}; !slices.Equal(fc.placementHeaders, want) {
		t.Errorf("OpenStack-API-Version headers = %q, want %q", fc.placementHeaders, want)
	}
}

// TestNewPlacementClientWithoutEndpoint asserts a cloud whose catalog offers no
// placement endpoint for the entry's region fails in the constructor with the
// wrapped endpoint lookup error.
func TestNewPlacementClientWithoutEndpoint(t *testing.T) {
	fc := newFakeCloud(t)
	t.Setenv("OS_REGION_NAME", "")
	t.Setenv("OS_INTERFACE", "")
	writeCloudsWith(t, "region_name: RegionTwo\n", credentialAuth(fc.authURL()))

	client, err := NewPlacementClient(t.Context(), "fake")
	if err == nil {
		t.Fatalf("NewPlacementClient = %v, want an error", client)
	}
	if client != nil {
		t.Errorf("expected nil client on error, got %v", client)
	}
	if !strings.HasPrefix(err.Error(), "creating placement v1 client: ") {
		t.Errorf("error %q does not start with %q", err.Error(), "creating placement v1 client: ")
	}
	var notFound *gophercloud.ErrEndpointNotFound
	if !errors.As(err, &notFound) {
		t.Errorf("error %v does not wrap gophercloud.ErrEndpointNotFound", err)
	}
}

// TestNewLoadBalancerStackResolvesV2 asserts the load-balancer client accepts
// the unversioned catalog URL Octavia publishes and addresses its resources
// below v2.0/ of it, and that the stack carries a network client too.
func TestNewLoadBalancerStackResolvesV2(t *testing.T) {
	fc := newFakeCloud(t)
	writeClouds(t, credentialAuth(fc.authURL()))

	stack, err := NewLoadBalancerStack(t.Context(), "fake")
	if err != nil {
		t.Fatalf("NewLoadBalancerStack: %v", err)
	}
	if got, want := stack.LoadBalancer.ServiceURL("lbaas", "loadbalancers"), fc.srv.URL+"/load-balancer/v2.0/lbaas/loadbalancers"; got != want {
		t.Errorf("load balancers URL = %q, want %q", got, want)
	}
	if stack.Network == nil {
		t.Error("NewLoadBalancerStack returned no network client")
	}
}

// TestNewLoadBalancerStackWithoutEndpoint asserts a cloud whose catalog offers
// no load-balancer endpoint for the entry's region fails in the constructor
// with the wrapped endpoint lookup error, before the network client is built.
func TestNewLoadBalancerStackWithoutEndpoint(t *testing.T) {
	fc := newFakeCloud(t)
	t.Setenv("OS_REGION_NAME", "")
	t.Setenv("OS_INTERFACE", "")
	writeCloudsWith(t, "region_name: RegionTwo\n", credentialAuth(fc.authURL()))

	stack, err := NewLoadBalancerStack(t.Context(), "fake")
	if err == nil {
		t.Fatalf("NewLoadBalancerStack = %v, want an error", stack)
	}
	if stack != nil {
		t.Errorf("expected nil stack on error, got %v", stack)
	}
	if !strings.HasPrefix(err.Error(), "creating load balancer v2 client: ") {
		t.Errorf("error %q does not start with %q", err.Error(), "creating load balancer v2 client: ")
	}
	var notFound *gophercloud.ErrEndpointNotFound
	if !errors.As(err, &notFound) {
		t.Errorf("error %v does not wrap gophercloud.ErrEndpointNotFound", err)
	}
}

// TestExpiredTokenIsRenewedAndRequestRetried asserts a request rejected with
// 401 gets a fresh token and is sent again with it, so the caller sees success.
func TestExpiredTokenIsRenewedAndRequestRetried(t *testing.T) {
	fc := newFakeCloud(t)
	fc.networks = func(token string) (int, string) {
		if token == "tok-1" {
			return http.StatusUnauthorized, unauthorizedBody
		}
		return http.StatusOK, `{"networks":[]}`
	}
	client := networkClient(t, fc)

	if err := listNetworks(t.Context(), client); err != nil {
		t.Fatalf("listing networks after the token expired: %v", err)
	}
	if got := fc.tokenCount(); got != 2 {
		t.Errorf("token requests = %d, want 2", got)
	}
	if got, want := fc.seenTokens(), []string{"tok-1", "tok-2"}; !slices.Equal(got, want) {
		t.Errorf("network list tokens = %q, want %q", got, want)
	}
}

// TestConcurrentExpiryReauthenticatesOnce asserts that eight requests failing
// on the same expired token share one re-authentication.
func TestConcurrentExpiryReauthenticatesOnce(t *testing.T) {
	fc := newFakeCloud(t)
	var expired atomic.Bool
	fc.networks = func(token string) (int, string) {
		if token == "tok-1" && expired.Load() {
			return http.StatusUnauthorized, unauthorizedBody
		}
		return http.StatusOK, `{"networks":[]}`
	}
	client := networkClient(t, fc)

	if err := listNetworks(t.Context(), client); err != nil {
		t.Fatalf("listing networks before the token expired: %v", err)
	}
	expired.Store(true)

	var (
		wg   sync.WaitGroup
		errs [8]error
	)
	for i := range errs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errs[i] = listNetworks(t.Context(), client)
		}()
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Errorf("list %d after the token expired: %v", i, err)
		}
	}
	if got := fc.tokenCount(); got != 2 {
		t.Errorf("token requests = %d, want 2", got)
	}
}

// TestPersistent401AfterReauth asserts a request still rejected after one
// re-authentication fails as a 401, without a second re-authentication.
func TestPersistent401AfterReauth(t *testing.T) {
	fc := newFakeCloud(t)
	fc.networks = func(string) (int, string) { return http.StatusUnauthorized, unauthorizedBody }
	client := networkClient(t, fc)

	err := listNetworks(t.Context(), client)
	if !errors.As(err, new(*gophercloud.ErrErrorAfterReauthentication)) {
		t.Errorf("list error = %v, want an ErrErrorAfterReauthentication", err)
	}
	var code gophercloud.ErrUnexpectedResponseCode
	if !errors.As(err, &code) || code.Actual != http.StatusUnauthorized {
		t.Errorf("list error = %v, want it to unwrap to a 401 response", err)
	}
	if got := fc.tokenCount(); got != 2 {
		t.Errorf("token requests = %d, want 2", got)
	}
}

// TestFailedReauthIsReported asserts a re-authentication Keystone rejects fails
// the request with the re-authentication error, which is not a response code.
func TestFailedReauthIsReported(t *testing.T) {
	fc := newFakeCloud(t)
	fc.maxTokens = 1
	fc.networks = func(token string) (int, string) {
		if token == "tok-1" {
			return http.StatusUnauthorized, unauthorizedBody
		}
		return http.StatusOK, `{"networks":[]}`
	}
	client := networkClient(t, fc)

	err := listNetworks(t.Context(), client)
	if !errors.As(err, new(*gophercloud.ErrUnableToReauthenticate)) {
		t.Errorf("list error = %v, want an ErrUnableToReauthenticate", err)
	}
	if errors.As(err, new(gophercloud.ErrUnexpectedResponseCode)) {
		t.Errorf("list error = %v unwraps to a response code, want none", err)
	}
	if err == nil || !strings.HasPrefix(err.Error(), "Unable to re-authenticate:") {
		t.Errorf("list error = %v, want it to start with %q", err, "Unable to re-authenticate:")
	}
	if got := fc.tokenCount(); got != 2 {
		t.Errorf("token requests = %d, want 2", got)
	}
}

// TestPreIssuedTokenDisablesReauth asserts an entry that authenticates with a
// pre-issued token still authenticates, without re-authentication, which
// gophercloud refuses for an unscoped token.
func TestPreIssuedTokenDisablesReauth(t *testing.T) {
	fc := newFakeCloud(t)
	writeClouds(t, "auth_url: "+fc.authURL()+"\ntoken: pre-issued\n")

	client, err := NewNetworkClient(t.Context(), "fake")
	if err != nil {
		t.Fatalf("NewNetworkClient: %v", err)
	}
	if client.ReauthFunc != nil {
		t.Error("a pre-issued token built a provider client that re-authenticates")
	}
}

// TestUnreachableKeystoneFailsProviderCreation asserts a Keystone nobody answers
// fails the constructor with the wrapped dial error and no client.
func TestUnreachableKeystoneFailsProviderCreation(t *testing.T) {
	dead := httptest.NewServer(http.NotFoundHandler())
	dead.Close()
	writeClouds(t, credentialAuth(dead.URL+"/v3"))

	client, err := NewNetworkClient(t.Context(), "fake")
	if client != nil {
		t.Errorf("expected nil client on error, got %v", client)
	}
	if err == nil || !strings.HasPrefix(err.Error(), "creating provider client:") {
		t.Fatalf("error = %v, want it to start with %q", err, "creating provider client:")
	}
	var opErr *net.OpError
	if !errors.As(err, &opErr) || opErr.Op != "dial" {
		t.Errorf("error = %v, want it to wrap the dial error", err)
	}
}

// TestIdentityEndpoint asserts the entry's auth_url and TLS settings come back
// without a request to Keystone.
func TestIdentityEndpoint(t *testing.T) {
	var requests atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	writeCloudsWith(t, "verify: false\n", credentialAuth(srv.URL+"/v3"))

	authURL, tlsConfig, err := IdentityEndpoint("fake")
	if err != nil {
		t.Fatalf("IdentityEndpoint: %v", err)
	}
	if authURL != srv.URL+"/v3" {
		t.Errorf("auth URL = %q, want %q", authURL, srv.URL+"/v3")
	}
	if tlsConfig == nil || !tlsConfig.InsecureSkipVerify {
		t.Errorf("TLS config = %+v, want verification off as the entry says", tlsConfig)
	}
	if n := requests.Load(); n != 0 {
		t.Errorf("IdentityEndpoint sent %d request(s) to Keystone, want 0", n)
	}
}

// TestIdentityEndpointWithoutAuthURL asserts an entry that names no auth_url
// fails with an error naming the entry, whether its auth block lacks the key,
// is written without children, or is missing altogether. gophercloud's
// clouds.Parse panics on an entry without an auth block, so the last two
// cases crash the process unless IdentityEndpoint handles them.
func TestIdentityEndpointWithoutAuthURL(t *testing.T) {
	for _, tc := range []struct {
		name string
		doc  string
	}{
		{"auth block without auth_url", "clouds:\n  fake:\n    auth:\n      username: u\n      password: p\n"},
		{"auth block without children", "clouds:\n  fake:\n    region_name: RegionOne\n    auth:\n"},
		{"no auth block", "clouds:\n  fake:\n    region_name: RegionOne\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			writeCloudsYAML(t, tc.doc)

			authURL, tlsConfig, err := IdentityEndpoint("fake")
			if err == nil {
				t.Fatalf("IdentityEndpoint = %q, want an error", authURL)
			}
			if want := `clouds.yaml entry "fake" has no auth_url`; err.Error() != want {
				t.Errorf("error = %q, want %q", err, want)
			}
			if authURL != "" || tlsConfig != nil {
				t.Errorf("IdentityEndpoint = %q, %+v, want nothing next to the error", authURL, tlsConfig)
			}
		})
	}
}

// TestIdentityEndpointAuthFromSecureYAML asserts an entry whose auth block
// lives only in the secure.yaml next to clouds.yaml still yields its
// auth_url: an entry is judged after gophercloud merged the two files, not by
// clouds.yaml alone.
func TestIdentityEndpointAuthFromSecureYAML(t *testing.T) {
	dir := writeCloudsYAML(t, "clouds:\n  fake:\n    region_name: RegionOne\n")
	secure := "clouds:\n  fake:\n    auth:\n      auth_url: https://keystone.invalid/v3\n"
	if err := os.WriteFile(filepath.Join(dir, "secure.yaml"), []byte(secure), 0o600); err != nil {
		t.Fatalf("writing secure.yaml: %v", err)
	}

	authURL, _, err := IdentityEndpoint("fake")
	if err != nil {
		t.Fatalf("IdentityEndpoint: %v", err)
	}
	if want := "https://keystone.invalid/v3"; authURL != want {
		t.Errorf("auth URL = %q, want %q", authURL, want)
	}
}

// TestSecureYAMLNextToConfigFile asserts that every reader of clouds.yaml merges
// the secure.yaml next to the file OS_CLIENT_CONFIG_FILE names. The working
// directory holds a secure.yaml with an entry of the same name for another
// cloud, which none of them may read.
func TestSecureYAMLNextToConfigFile(t *testing.T) {
	for _, tc := range []struct {
		name string
		// authURL returns the auth_url the reader took from the entry "fake".
		authURL func(ctx context.Context) (string, error)
	}{
		{"newProvider", func(ctx context.Context) (string, error) {
			provider, _, err := newProvider(ctx, "fake")
			if err != nil {
				return "", err
			}
			return provider.IdentityEndpoint, nil
		}},
		{"NewPasswordIdentity", func(ctx context.Context) (string, error) {
			id, err := NewPasswordIdentity(ctx, "fake")
			if err != nil {
				return "", err
			}
			return id.Identity.IdentityEndpoint, nil
		}},
		{"IdentityEndpoint", func(context.Context) (string, error) {
			authURL, _, err := IdentityEndpoint("fake")
			return authURL, err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fc := newFakeCloud(t)
			dir := writeCloudsYAML(t, "clouds:\n  fake:\n    region_name: RegionOne\n    auth:\n"+
				"      username: u\n      password: p\n      project_name: p\n      user_domain_name: d\n      project_domain_name: d\n")
			other := t.TempDir()
			for path, authURL := range map[string]string{dir: fc.authURL(), other: "http://127.0.0.1:1/v3"} {
				secure := "clouds:\n  fake:\n    auth:\n      auth_url: " + authURL + "\n"
				if err := os.WriteFile(filepath.Join(path, "secure.yaml"), []byte(secure), 0o600); err != nil {
					t.Fatalf("writing secure.yaml: %v", err)
				}
			}
			t.Chdir(other)

			got, err := tc.authURL(t.Context())
			if err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			if strings.TrimSuffix(got, "/") != fc.authURL() {
				t.Errorf("auth URL = %q, want %q from the secure.yaml next to clouds.yaml", got, fc.authURL())
			}
		})
	}
}

func TestIdentityEndpointMissingCloud(t *testing.T) {
	writeClouds(t, credentialAuth("https://keystone.invalid/v3"))

	authURL, _, err := IdentityEndpoint("other")
	if err == nil {
		t.Fatalf("IdentityEndpoint = %q, want an error", authURL)
	}
	if !strings.HasPrefix(err.Error(), "parsing clouds.yaml: ") || !strings.Contains(err.Error(), `"other"`) {
		t.Errorf("error = %q, want a clouds.yaml parse error naming the cloud", err)
	}
}

// TestNewPasswordIdentity asserts a password entry yields the user and domain
// of its token, which differ from the entry's own username here, the entry's
// password, and its TLS settings.
func TestNewPasswordIdentity(t *testing.T) {
	fc := newFakeCloud(t)
	writeCloudsWith(t, "verify: false\n", credentialAuth(fc.authURL()))

	id, err := NewPasswordIdentity(t.Context(), "fake")
	if err != nil {
		t.Fatalf("NewPasswordIdentity: %v", err)
	}
	if id.Username != "token-user" || id.DomainID != "did" || id.DomainName != "Users" {
		t.Errorf("user = %q in %q (%q), want token-user in did (Users)", id.Username, id.DomainID, id.DomainName)
	}
	if id.Password != "p" {
		t.Errorf("password = %q, want the entry's", id.Password)
	}
	if id.TLS == nil || !id.TLS.InsecureSkipVerify {
		t.Errorf("TLS = %+v, want verification off as the entry says", id.TLS)
	}
	if id.Identity == nil || id.Identity.Endpoint != fc.srv.URL+"/identity/v3/" {
		t.Errorf("identity client = %+v, want the catalog's identity endpoint", id.Identity)
	}
	if id.Identity.ReauthFunc == nil {
		t.Error("a password entry built a client that never re-authenticates")
	}
}

// TestNewPasswordIdentityApplicationCredential asserts an application
// credential entry authenticates and yields an empty password.
func TestNewPasswordIdentityApplicationCredential(t *testing.T) {
	fc := newFakeCloud(t)
	writeCloudsWith(t, "auth_type: v3applicationcredential\n",
		"auth_url: "+fc.authURL()+"\napplication_credential_id: acid\napplication_credential_secret: acsecret\n")

	id, err := NewPasswordIdentity(t.Context(), "fake")
	if err != nil {
		t.Fatalf("NewPasswordIdentity: %v", err)
	}
	if id.Password != "" {
		t.Errorf("password = %q, want empty for an application credential", id.Password)
	}
	if id.Username != "token-user" {
		t.Errorf("user = %q, want the token's", id.Username)
	}
}

// TestNewPasswordIdentityPreIssuedToken asserts an entry with a pre-issued
// token reads the user from a GET of that token.
func TestNewPasswordIdentityPreIssuedToken(t *testing.T) {
	fc := newFakeCloud(t)
	writeClouds(t, "auth_url: "+fc.authURL()+"\ntoken: pre-issued\n")

	id, err := NewPasswordIdentity(t.Context(), "fake")
	if err != nil {
		t.Fatalf("NewPasswordIdentity: %v", err)
	}
	if id.Username != "token-user" || id.Password != "" {
		t.Errorf("identity = %q with password %q, want token-user without one", id.Username, id.Password)
	}
}

// TestNewPasswordIdentityErrors asserts the wrapping of each failure: a 401
// on the token request, an entry without an auth block, and a token that
// names no user.
func TestNewPasswordIdentityErrors(t *testing.T) {
	keystone := func(status int, body string) string {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Subject-Token", "tok")
			w.WriteHeader(status)
			_, _ = fmt.Fprint(w, body)
		}))
		t.Cleanup(srv.Close)
		return srv.URL + "/v3"
	}

	t.Run("401", func(t *testing.T) {
		writeClouds(t, credentialAuth(keystone(http.StatusUnauthorized, unauthorizedBody)))
		_, err := NewPasswordIdentity(t.Context(), "fake")
		if err == nil || !strings.HasPrefix(err.Error(), "creating provider client: ") {
			t.Fatalf("error = %v, want it to start with %q", err, "creating provider client: ")
		}
		if !gophercloud.ResponseCodeIs(err, http.StatusUnauthorized) {
			t.Errorf("error = %v, want it to wrap the 401", err)
		}
		if strings.Contains(err.Error(), "password: p") {
			t.Errorf("error = %q carries the password", err)
		}
	})

	t.Run("no auth block", func(t *testing.T) {
		writeCloudsYAML(t, "clouds:\n  fake:\n    region_name: RegionOne\n")
		_, err := NewPasswordIdentity(t.Context(), "fake")
		if err == nil || !strings.HasPrefix(err.Error(), "parsing clouds.yaml: ") || !errors.Is(err, errNoAuthBlock) {
			t.Fatalf("error = %v, want parsing clouds.yaml wrapping errNoAuthBlock", err)
		}
	})

	t.Run("token without user", func(t *testing.T) {
		token := `{"token":{"expires_at":"2030-01-01T00:00:00Z","catalog":[{"type":"identity","endpoints":[{"interface":"public","region":"RegionOne","url":"http://127.0.0.1:1/v3/"}]}]}}`
		writeClouds(t, credentialAuth(keystone(http.StatusCreated, token)))
		_, err := NewPasswordIdentity(t.Context(), "fake")
		if err == nil || !strings.HasPrefix(err.Error(), "reading the token's user: ") {
			t.Fatalf("error = %v, want it to start with %q", err, "reading the token's user: ")
		}
	})
}
