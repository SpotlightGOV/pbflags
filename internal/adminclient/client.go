// Package adminclient provides an authenticated Connect RPC client for the
// pbflags admin API, suitable for use by the CLI.
package adminclient

import (
	"context"
	"fmt"
	"net/http"
	"os"

	"connectrpc.com/connect/v2"
	"connectrpc.com/connect/v2/connecthttp"

	"github.com/SpotlightGOV/pbflags/gen/pbflags/v1/pbflagsv1connect"
	"github.com/SpotlightGOV/pbflags/internal/credentials"
)

// DefaultURL is the default admin API address.
const DefaultURL = "http://localhost:9200"

// New creates an authenticated FlagAdminServiceClient. It loads credentials
// from the standard lookup chain (env var, then credentials file) and injects
// them as headers on every request.
//
// The admin URL is resolved from the url parameter, PBFLAGS_ADMIN_URL env var,
// or DefaultURL, in that order.
func New(url string) (pbflagsv1connect.FlagAdminServiceClient, error) {
	if url == "" {
		url = os.Getenv("PBFLAGS_ADMIN_URL")
	}
	if url == "" {
		url = DefaultURL
	}

	creds, err := credentials.Load()
	if err != nil {
		return nil, fmt.Errorf("load credentials: %w", err)
	}

	var interceptors []connect.ClientInterceptor
	if creds.Token != "" {
		interceptors = append(interceptors, authInterceptor(creds))
	}

	// No limit on response size: the server is the operator's own, and lists
	// of flags or audit entries can be large.
	transport := connecthttp.NewTransport(http.DefaultClient, url, connecthttp.WithReadMaxBytes(0))
	return pbflagsv1connect.NewFlagAdminServiceClient(connect.NewClient(transport, interceptors...)), nil
}

// authInterceptor injects Authorization and X-Actor headers.
func authInterceptor(creds credentials.Credentials) connect.ClientInterceptor {
	return func(next connect.ClientFunc) connect.ClientFunc {
		return func(ctx context.Context, spec connect.Spec) (connect.ClientStream, error) {
			// connect.Client always attaches the CallInfo before interceptors
			// run. Fail if it ever doesn't, rather than send the call without
			// credentials.
			info, ok := connect.CallInfoForClientContext(ctx)
			if !ok {
				return nil, connect.NewError(connect.CodeInternal, "no call info to attach credentials to")
			}
			info.RequestHeader().Set("Authorization", "Bearer "+creds.Token)
			if creds.Actor != "" {
				info.RequestHeader().Set("X-Actor", creds.Actor)
			}
			return next(ctx, spec)
		}
	}
}
