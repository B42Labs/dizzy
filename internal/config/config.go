// Package config builds authenticated OpenStack service clients from the
// standard clouds.yaml configuration.
//
// When the clouds.yaml entry holds credentials rather than a pre-issued token,
// every client re-authenticates on a 401 and repeats the request once. A
// request with a raw body must therefore pass an io.ReadSeeker, which
// gophercloud rewinds before the repeat; a plain io.Reader is resent drained.
// net/http may still read the first attempt after its 401 returned, so the body
// must also be an io.Closer whose rewind waits for the transport's Close. A
// request whose 401 is its own outcome, such as authenticating as another user,
// must go through a copy of the client whose ProviderClient has no ReauthFunc.
//
// NewKubeClient builds the Kubernetes dynamic client the c5c3 namespace orders
// through, from a kubeconfig or the pod's service account, and
// IdentityEndpoint reads a clouds.yaml entry's Keystone URL and TLS settings
// without authenticating. NewPasswordIdentity authenticates an entry and
// returns what the horizon namespace logs in to the dashboard with: the
// token's user and domain, the entry's password and its TLS settings.
//
// Every provider client sends its requests through a transport of its own
// that NewTransport builds, whose HTTP/2 health check closes a connection
// whose peer vanished without a reset at most 30 s after the peer's last
// frame.
package config

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net/http"
	"os"
	"runtime"

	"github.com/gophercloud/gophercloud/v2"
	"github.com/gophercloud/gophercloud/v2/openstack"
	gcconfig "github.com/gophercloud/gophercloud/v2/openstack/config"
	"github.com/gophercloud/gophercloud/v2/openstack/config/clouds"
	"github.com/gophercloud/gophercloud/v2/openstack/identity/v3/tokens"
)

// newProvider parses the clouds.yaml entry for cloudName (or $OS_CLOUD when
// empty), enables re-authentication, and authenticates one provider client.
func newProvider(ctx context.Context, cloudName string) (*gophercloud.ProviderClient, gophercloud.EndpointOpts, error) {
	parseOpts := configFileOptions()
	if cloudName != "" {
		parseOpts = append(parseOpts, clouds.WithCloudName(cloudName))
	}

	authOptions, endpointOptions, tlsConfig, err := clouds.Parse(parseOpts...)
	if err != nil {
		return nil, gophercloud.EndpointOpts{}, fmt.Errorf("parsing clouds.yaml: %w", err)
	}

	// A request answered with 401 authenticates again with the clouds.yaml
	// credentials and is repeated once, so a run may outlive its token. An entry
	// that authenticates with a pre-issued token cannot obtain a fresh one, and
	// gophercloud refuses re-authentication for an unscoped token outright, so
	// such an entry keeps its single token.
	authOptions.AllowReauth = authOptions.TokenID == ""

	provider, err := gcconfig.NewProviderClient(ctx, authOptions, gcconfig.WithHTTPClient(http.Client{Transport: NewTransport(tlsConfig)}))
	if err != nil {
		return nil, gophercloud.EndpointOpts{}, fmt.Errorf("creating provider client: %w", err)
	}

	return provider, endpointOptions, nil
}

// configFileOptions returns the option that gives clouds.Parse the file
// $OS_CLIENT_CONFIG_FILE names as the location of clouds.yaml, or none when the
// variable is unset. clouds.Parse reads the variable itself, but gophercloud
// v2.16.0 merges the secure.yaml next to a clouds.yaml only when its caller gave
// the location. For a location from the environment it searches the working
// directory, ~/.config/openstack and /etc/openstack instead. That misses the
// credentials next to the file and can merge those of another cloud whose entry
// has the same name.
func configFileOptions() []clouds.ParseOption {
	file := os.Getenv("OS_CLIENT_CONFIG_FILE")
	if file == "" {
		return nil
	}
	return []clouds.ParseOption{clouds.WithLocations(file)}
}

// errNoAuthBlock is the error parseClouds returns for a clouds.yaml entry
// without an auth block.
var errNoAuthBlock = errors.New("the entry has no auth block")

// parseClouds is clouds.Parse for an entry that may have no auth block. In
// gophercloud v2.16.0, clouds.Parse reads the fields of the entry's auth block
// through a nil pointer when the entry, merged with secure.yaml and any public
// cloud profile, has none, and panics. parseClouds returns errNoAuthBlock for
// that panic. The check cannot run before the call, since only clouds.Parse
// knows which file its search found and what the merges gave. A panic that is
// not a runtime error does not come from that nil pointer and is passed on.
// IdentityEndpoint uses it because an --os-cloud entry for c5c3 needs no
// credentials, which makes an entry without an auth block likely there.
func parseClouds(opts ...clouds.ParseOption) (authOptions gophercloud.AuthOptions, endpointOptions gophercloud.EndpointOpts, tlsConfig *tls.Config, err error) {
	defer func() {
		if r := recover(); r != nil {
			if _, ok := r.(runtime.Error); !ok {
				panic(r)
			}
			err = errNoAuthBlock
		}
	}()
	return clouds.Parse(opts...)
}

// IdentityEndpoint returns the auth_url and the TLS configuration of the
// clouds.yaml entry cloudName. It authenticates nothing: the c5c3 namespace
// logs in with the credentials an order delivers and takes only where Keystone
// answers, and how to trust it, from the entry. An entry without auth_url, or
// without an auth block at all, is an error.
func IdentityEndpoint(cloudName string) (authURL string, tlsConfig *tls.Config, err error) {
	authOptions, _, tlsConfig, err := parseClouds(append(configFileOptions(), clouds.WithCloudName(cloudName))...)
	if errors.Is(err, errNoAuthBlock) {
		return "", nil, fmt.Errorf("clouds.yaml entry %q has no auth_url", cloudName)
	}
	if err != nil {
		return "", nil, fmt.Errorf("parsing clouds.yaml: %w", err)
	}
	if authOptions.IdentityEndpoint == "" {
		return "", nil, fmt.Errorf("clouds.yaml entry %q has no auth_url", cloudName)
	}
	return authOptions.IdentityEndpoint, tlsConfig, nil
}

// PasswordIdentity is an authenticated clouds.yaml entry together with what a
// login form needs from it. Identity is the IdentityV3 client of the entry.
// Username, DomainID and DomainName are those of the user the token names,
// so an entry that names its user by id still yields a name. Password is the
// entry's password, empty for an entry without one, such as an application
// credential. TLS is the entry's TLS configuration (cacert, verify, client
// certificate).
type PasswordIdentity struct {
	Identity   *gophercloud.ServiceClient
	Username   string
	DomainID   string
	DomainName string
	Password   string
	TLS        *tls.Config
}

// NewPasswordIdentity authenticates the clouds.yaml entry cloudName (or
// $OS_CLOUD when empty) and returns its PasswordIdentity. It parses through
// parseClouds, so an entry without an auth block is an error rather than a
// panic, and enables re-authentication as newProvider does. The user is read
// from the cached token result, or, for an entry that carries a pre-issued
// token, from a GET of that token. A wrong password fails here with the 401
// Keystone sent, before anything else is sent anywhere.
func NewPasswordIdentity(ctx context.Context, cloudName string) (*PasswordIdentity, error) {
	parseOpts := configFileOptions()
	if cloudName != "" {
		parseOpts = append(parseOpts, clouds.WithCloudName(cloudName))
	}
	authOptions, endpointOptions, tlsConfig, err := parseClouds(parseOpts...)
	if err != nil {
		return nil, fmt.Errorf("parsing clouds.yaml: %w", err)
	}
	authOptions.AllowReauth = authOptions.TokenID == ""

	provider, err := gcconfig.NewProviderClient(ctx, authOptions, gcconfig.WithHTTPClient(http.Client{Transport: NewTransport(tlsConfig)}))
	if err != nil {
		return nil, fmt.Errorf("creating provider client: %w", err)
	}
	client, err := openstack.NewIdentityV3(provider, endpointOptions)
	if err != nil {
		return nil, fmt.Errorf("creating identity v3 client: %w", err)
	}

	user, err := tokenUser(ctx, client)
	if err != nil {
		return nil, fmt.Errorf("reading the token's user: %w", err)
	}
	return &PasswordIdentity{
		Identity:   client,
		Username:   user.Name,
		DomainID:   user.Domain.ID,
		DomainName: user.Domain.Name,
		Password:   authOptions.Password,
		TLS:        tlsConfig,
	}, nil
}

// tokenUser returns the user the client's token names: from the cached
// result of the token request, or from a GET of the current token when the
// client holds no such result. A token that names no user, or a user without
// a name, is an error.
func tokenUser(ctx context.Context, client *gophercloud.ServiceClient) (*tokens.User, error) {
	var (
		user *tokens.User
		err  error
	)
	switch ar := client.GetAuthResult().(type) {
	case tokens.CreateResult:
		user, err = ar.ExtractUser()
	case tokens.GetResult:
		user, err = ar.ExtractUser()
	default:
		token := client.Token()
		if token == "" {
			return nil, errors.New("no token available")
		}
		res := tokens.Get(ctx, client, token)
		if res.Err != nil {
			return nil, res.Err
		}
		user, err = res.ExtractUser()
	}
	if err != nil {
		return nil, err
	}
	if user == nil || user.Name == "" {
		return nil, errors.New("the token names no user")
	}
	return user, nil
}

// NewNetworkClient authenticates against the cloud described in clouds.yaml and
// returns a NetworkV2 (Neutron) service client. When cloudName is empty the
// cloud is selected from the OS_CLOUD environment variable, following the
// standard clouds.yaml search paths.
func NewNetworkClient(ctx context.Context, cloudName string) (*gophercloud.ServiceClient, error) {
	provider, endpointOptions, err := newProvider(ctx, cloudName)
	if err != nil {
		return nil, err
	}

	client, err := openstack.NewNetworkV2(provider, endpointOptions)
	if err != nil {
		return nil, fmt.Errorf("creating network v2 client: %w", err)
	}

	return client, nil
}

// NewBlockStorageClient authenticates against the cloud described in clouds.yaml
// and returns a BlockStorageV3 (Cinder) service client. When cloudName is empty
// the cloud is selected from the OS_CLOUD environment variable, following the
// standard clouds.yaml search paths.
func NewBlockStorageClient(ctx context.Context, cloudName string) (*gophercloud.ServiceClient, error) {
	provider, endpointOptions, err := newProvider(ctx, cloudName)
	if err != nil {
		return nil, err
	}

	client, err := openstack.NewBlockStorageV3(provider, endpointOptions)
	if err != nil {
		return nil, fmt.Errorf("creating block storage v3 client: %w", err)
	}

	return client, nil
}

// NewIdentityClient authenticates against the cloud described in clouds.yaml and
// returns an IdentityV3 (Keystone) service client. When cloudName is empty the
// cloud is selected from the OS_CLOUD environment variable, following the
// standard clouds.yaml search paths. It is NewIdentityStack without the
// endpoint options, for the callers that only talk to Keystone.
func NewIdentityClient(ctx context.Context, cloudName string) (*gophercloud.ServiceClient, error) {
	stack, err := NewIdentityStack(ctx, cloudName)
	if err != nil {
		return nil, err
	}

	return stack.Identity, nil
}

// IdentityStack is the identity client of a clouds.yaml entry together with
// the endpoint options the entry selects endpoints with: its region and
// interface. A caller that resolves endpoints from a token's catalog applies
// the same options.
type IdentityStack struct {
	Identity     *gophercloud.ServiceClient
	EndpointOpts gophercloud.EndpointOpts
}

// NewIdentityStack authenticates against the cloud described in clouds.yaml and
// returns its IdentityV3 (Keystone) service client with the entry's endpoint
// options, as clouds.yaml gave them: no service type is set, so a caller sets
// the type of each service it resolves. When cloudName is empty the cloud is
// selected from the OS_CLOUD environment variable, following the standard
// clouds.yaml search paths.
func NewIdentityStack(ctx context.Context, cloudName string) (*IdentityStack, error) {
	provider, endpointOptions, err := newProvider(ctx, cloudName)
	if err != nil {
		return nil, err
	}

	client, err := openstack.NewIdentityV3(provider, endpointOptions)
	if err != nil {
		return nil, fmt.Errorf("creating identity v3 client: %w", err)
	}

	return &IdentityStack{Identity: client, EndpointOpts: endpointOptions}, nil
}

// NewImageClient authenticates against the cloud described in clouds.yaml and
// returns an ImageV2 (Glance) service client. When cloudName is empty the cloud
// is selected from the OS_CLOUD environment variable, following the standard
// clouds.yaml search paths.
func NewImageClient(ctx context.Context, cloudName string) (*gophercloud.ServiceClient, error) {
	provider, endpointOptions, err := newProvider(ctx, cloudName)
	if err != nil {
		return nil, err
	}

	client, err := openstack.NewImageV2(provider, endpointOptions)
	if err != nil {
		return nil, fmt.Errorf("creating image v2 client: %w", err)
	}

	return client, nil
}

// NewKeyManagerClient authenticates against the cloud described in clouds.yaml
// and returns a KeyManagerV1 (Barbican) service client. Barbican's catalog URL
// carries no version, so the client confirms v1 from the endpoint's version
// document and appends v1/ to the endpoint for its requests. A cloud whose
// catalog has no key-manager endpoint fails here, before any resource is
// written. When cloudName is empty the cloud is selected from the OS_CLOUD
// environment variable, following the standard clouds.yaml search paths.
func NewKeyManagerClient(ctx context.Context, cloudName string) (*gophercloud.ServiceClient, error) {
	provider, endpointOptions, err := newProvider(ctx, cloudName)
	if err != nil {
		return nil, err
	}

	client, err := openstack.NewKeyManagerV1(provider, endpointOptions)
	if err != nil {
		return nil, fmt.Errorf("creating key manager v1 client: %w", err)
	}

	return client, nil
}

// NewDNSClient authenticates against the cloud described in clouds.yaml and
// returns a DNSV2 (Designate) service client. Designate's catalog URL carries no
// version, so the client confirms v2 from the endpoint's version document and
// appends v2/ to the endpoint for its requests. A cloud whose catalog has no dns
// endpoint fails here, before any resource is written. When cloudName is empty
// the cloud is selected from the OS_CLOUD environment variable, following the
// standard clouds.yaml search paths.
func NewDNSClient(ctx context.Context, cloudName string) (*gophercloud.ServiceClient, error) {
	provider, endpointOptions, err := newProvider(ctx, cloudName)
	if err != nil {
		return nil, err
	}

	client, err := openstack.NewDNSV2(provider, endpointOptions)
	if err != nil {
		return nil, fmt.Errorf("creating dns v2 client: %w", err)
	}

	return client, nil
}

// placementMicroversion is the Placement API microversion the client is pinned
// to. 1.38 (Xena) is the lowest one with consumer_type, which lets cleanup tell
// dizzy's consumers from all others. It includes parent_provider_uuid (1.14),
// generation-checked aggregates (1.19), and consumer_generation (1.28).
const placementMicroversion = "1.38"

// NewPlacementClient authenticates against the cloud described in clouds.yaml
// and returns a PlacementV1 service client pinned to placementMicroversion. The
// client does not check that the cloud supports that microversion; a command
// does so with placement.CheckMicroversion before it writes. A cloud whose
// catalog has no placement endpoint fails here, before any resource is written.
// When cloudName is empty the cloud is selected from the OS_CLOUD environment
// variable, following the standard clouds.yaml search paths.
func NewPlacementClient(ctx context.Context, cloudName string) (*gophercloud.ServiceClient, error) {
	provider, endpointOptions, err := newProvider(ctx, cloudName)
	if err != nil {
		return nil, err
	}

	client, err := openstack.NewPlacementV1(provider, endpointOptions)
	if err != nil {
		return nil, fmt.Errorf("creating placement v1 client: %w", err)
	}
	client.Microversion = placementMicroversion

	return client, nil
}

// ComputeStack bundles the four service clients a Nova run needs, all built from
// one authentication: Compute (Nova) for servers and their attachments, Network
// (Neutron) for the companion networks/subnets/ports, BlockStorage (Cinder) for
// the data volumes, and Image (Glance) for resolving the boot image by name.
type ComputeStack struct {
	Compute      *gophercloud.ServiceClient
	Network      *gophercloud.ServiceClient
	BlockStorage *gophercloud.ServiceClient
	Image        *gophercloud.ServiceClient
}

// novaMicroversion is the compute API microversion the stack pins its Nova
// client to. It is required so os-migrateLive accepts block_migration: "auto"
// (valid at 2.25 / Mitaka); every other compute call the run makes is unchanged
// under 2.25.
const novaMicroversion = "2.25"

// NewComputeStack authenticates once against the cloud described in clouds.yaml
// and returns the four service clients a Nova run drives. When cloudName is empty
// the cloud is selected from the OS_CLOUD environment variable, following the
// standard clouds.yaml search paths.
func NewComputeStack(ctx context.Context, cloudName string) (*ComputeStack, error) {
	provider, endpointOptions, err := newProvider(ctx, cloudName)
	if err != nil {
		return nil, err
	}

	compute, err := openstack.NewComputeV2(provider, endpointOptions)
	if err != nil {
		return nil, fmt.Errorf("creating compute v2 client: %w", err)
	}
	compute.Microversion = novaMicroversion

	network, err := openstack.NewNetworkV2(provider, endpointOptions)
	if err != nil {
		return nil, fmt.Errorf("creating network v2 client: %w", err)
	}

	blockStorage, err := openstack.NewBlockStorageV3(provider, endpointOptions)
	if err != nil {
		return nil, fmt.Errorf("creating block storage v3 client: %w", err)
	}

	image, err := openstack.NewImageV2(provider, endpointOptions)
	if err != nil {
		return nil, fmt.Errorf("creating image v2 client: %w", err)
	}

	return &ComputeStack{Compute: compute, Network: network, BlockStorage: blockStorage, Image: image}, nil
}

// LoadBalancerStack bundles the two service clients an Octavia run needs, both
// built from one authentication: LoadBalancer (Octavia) for the load balancers,
// listeners, pools, members, and health monitors, and Network (Neutron) for the
// VIP networks and their subnets.
type LoadBalancerStack struct {
	LoadBalancer *gophercloud.ServiceClient // Octavia v2
	Network      *gophercloud.ServiceClient // Neutron, for the VIP networks
}

// NewLoadBalancerStack authenticates once against the cloud described in
// clouds.yaml and returns the two service clients an Octavia run drives. The
// load-balancer client resolves the load-balancer catalog type and addresses
// its resources below v2.0/ of the endpoint; Octavia takes no microversion
// header. A cloud whose catalog has no load-balancer endpoint fails here, before
// any resource is written. When cloudName is empty the cloud is selected from
// the OS_CLOUD environment variable, following the standard clouds.yaml search
// paths.
func NewLoadBalancerStack(ctx context.Context, cloudName string) (*LoadBalancerStack, error) {
	provider, endpointOptions, err := newProvider(ctx, cloudName)
	if err != nil {
		return nil, err
	}

	loadBalancer, err := openstack.NewLoadBalancerV2(provider, endpointOptions)
	if err != nil {
		return nil, fmt.Errorf("creating load balancer v2 client: %w", err)
	}

	network, err := openstack.NewNetworkV2(provider, endpointOptions)
	if err != nil {
		return nil, fmt.Errorf("creating network v2 client: %w", err)
	}

	return &LoadBalancerStack{LoadBalancer: loadBalancer, Network: network}, nil
}
