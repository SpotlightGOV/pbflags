package adminclient

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"

	pbflagsv1 "github.com/SpotlightGOV/pbflags/gen/pbflags/v1"
)

// TestNewSendsCredentials checks that the credentials reach the wire, and that
// no headers are sent without a token.
func TestNewSendsCredentials(t *testing.T) {
	for _, tc := range []struct {
		name, token, actor  string
		wantAuth, wantActor string
	}{
		{"token and actor", "secret", "alice", "Bearer secret", "alice"},
		{"token only", "secret", "", "Bearer secret", ""},
		{"no token", "", "", "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got http.Header
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got = r.Header.Clone()
				w.Header().Set("Content-Type", "application/proto")
			}))
			defer srv.Close()

			t.Setenv("PBFLAGS_CONFIG_DIR", t.TempDir())
			t.Setenv("PBFLAGS_TOKEN", tc.token)
			t.Setenv("PBFLAGS_ACTOR", tc.actor)
			client, err := New(srv.URL)
			require.NoError(t, err)
			_, err = client.ListFeatures(context.Background(), &pbflagsv1.ListFeaturesRequest{})
			require.NoError(t, err)
			require.Equal(t, tc.wantAuth, got.Get("Authorization"))
			require.Equal(t, tc.wantActor, got.Get("X-Actor"))
		})
	}
}
