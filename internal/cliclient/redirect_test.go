package cliclient

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRefuseOtherHosts(t *testing.T) {
	for _, tc := range []struct {
		from, to string
		follow   bool
	}{
		{"http://p.example/a", "http://p.example/b", true},
		{"http://p.example:8080/a", "http://p.example:8080/b", true},
		{"http://p.example/a", "https://p.example/a", true},
		{"http://p.example:80/a", "https://p.example/a", true},
		{"http://p.example:80/a", "https://p.example:443/a", true},
		{"http://p.example/a", "http://login.example/a", false},
		{"http://p.example:8080/a", "http://p.example:9090/a", false},
		{"http://p.example:8080/a", "https://p.example/a", false},
		{"https://p.example/a", "http://p.example/a", false},
	} {
		from, err := http.NewRequest(http.MethodGet, tc.from, http.NoBody)
		require.NoError(t, err)
		to, err := http.NewRequest(http.MethodGet, tc.to, http.NoBody)
		require.NoError(t, err)
		assert.Equal(t, tc.follow, refuseOtherHosts(to, []*http.Request{from}) == nil, "%s to %s", tc.from, tc.to)
	}
}

func TestRefuseOtherHosts_AChainDoesNotGoBackToHTTP(t *testing.T) {
	var chain []*http.Request
	for _, u := range []string{"http://p.example/a", "https://p.example/a", "http://p.example/b"} {
		req, err := http.NewRequest(http.MethodGet, u, http.NoBody)
		require.NoError(t, err)
		chain = append(chain, req)
	}
	assert.NoError(t, refuseOtherHosts(chain[1], chain[:1]))
	assert.Error(t, refuseOtherHosts(chain[2], chain[:2]))
}
