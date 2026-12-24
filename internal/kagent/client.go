// Package kagent lists and deletes an organization's sessions, and lists its
// Substrate actors, through the kagent controller, as the operator's
// ServiceAccount.
//
// The controller authenticates the ServiceAccount's projected token (its
// machine audience) and reviews each call against RBAC: a listing of every
// creator's sessions as a cluster-wide `list` on sessions.api.kagent.dev, a
// delete of another creator's session as a cluster-wide `delete` there, and a
// listing of actors as `list` on substrateactors.api.kagent.dev. The
// agent-platform chart grants the operator all three.
package kagent

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"

	apiv1 "github.com/giantswarm/agent-platform-operator/internal/kagent/gen/kagent/api/v1"
)

// Target schemes: plaintext h2c (an in-cluster Service) and TLS.
const (
	schemePlaintext = "grpc"
	schemeTLS       = "grpcs"
)

const (
	// pageSize is the controller's cap for a page.
	pageSize = 100
	// maxPages bounds how far a listing is followed, so a misbehaving
	// next_page_token cannot loop forever.
	maxPages = 1000
	// callTimeout bounds every call, so a controller that stops answering
	// never holds the reconciler.
	callTimeout = `{"methodConfig": [{"name": [{}], "timeout": "30s"}]}`
)

// ErrPageLimit is returned when a listing has more pages than the operator
// follows.
var ErrPageLimit = errors.New("the listing has more pages than the operator follows")

// Dial returns a connection to the controller at target, grpc://host:port or
// grpcs://host[:port] (443 by default, verified against the system roots). It
// connects on the first call, and sends the token in tokenFile as the bearer
// of every call.
func Dial(target, tokenFile string) (*grpc.ClientConn, error) {
	hostPort, useTLS, err := parseTarget(target)
	if err != nil {
		return nil, err
	}
	if tokenFile == "" {
		return nil, fmt.Errorf("%s: no token file", target)
	}
	transport := insecure.NewCredentials()
	if useTLS {
		transport = credentials.NewTLS(&tls.Config{MinVersion: tls.VersionTLS12})
	}
	conn, err := grpc.NewClient(hostPort,
		grpc.WithTransportCredentials(transport),
		grpc.WithPerRPCCredentials(tokenFileCredentials(tokenFile)),
		// The timeout holds whatever service config DNS publishes.
		grpc.WithDisableServiceConfig(),
		grpc.WithDefaultServiceConfig(callTimeout))
	if err != nil {
		return nil, fmt.Errorf("dial %s: %w", target, err)
	}
	return conn, nil
}

// tokenFileCredentials sends the ServiceAccount token in the file as the
// bearer, read at each call: the kubelet rotates it.
type tokenFileCredentials string

// GetRequestMetadata is the authorization metadata of one call.
func (f tokenFileCredentials) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	token, err := os.ReadFile(string(f))
	if err != nil {
		return nil, fmt.Errorf("read the ServiceAccount token: %w", err)
	}
	return map[string]string{"authorization": "Bearer " + strings.TrimSpace(string(token))}, nil
}

// RequireTransportSecurity is false: the controller's in-cluster Service
// serves plaintext h2c.
func (tokenFileCredentials) RequireTransportSecurity() bool { return false }

func parseTarget(target string) (hostPort string, useTLS bool, err error) {
	u, err := url.Parse(target)
	if err != nil {
		return "", false, fmt.Errorf("target %q: %w", target, err)
	}
	switch u.Scheme {
	case schemePlaintext:
	case schemeTLS:
		useTLS = true
	default:
		return "", false, fmt.Errorf("target %q must use the %s:// or %s:// scheme", target, schemePlaintext, schemeTLS)
	}
	if u.Host == "" || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.User != nil {
		return "", false, fmt.Errorf("target %q must be %s://host[:port] with no path", target, u.Scheme)
	}
	if u.Port() != "" {
		return u.Host, useTLS, nil
	}
	if !useTLS {
		return "", false, fmt.Errorf("target %q must name a port", target)
	}
	return net.JoinHostPort(u.Hostname(), "443"), true, nil
}

// eachPage calls list with the page to ask for until the response's page
// names no next one or list returns done.
func eachPage(list func(*apiv1.PageRequest) (next *apiv1.PageResponse, done bool, err error)) error {
	page := &apiv1.PageRequest{Limit: pageSize}
	for range maxPages {
		next, done, err := list(page)
		if err != nil {
			return err
		}
		if done || next.GetNextPageToken() == "" {
			return nil
		}
		page = &apiv1.PageRequest{Limit: pageSize, PageToken: next.GetNextPageToken()}
	}
	return ErrPageLimit
}
