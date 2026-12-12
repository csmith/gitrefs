package gitrefs

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	hash1 = "1111111111111111111111111111111111111111"
	hash2 = "2222222222222222222222222222222222222222"
	hash3 = "3333333333333333333333333333333333333333"
)

func pkt(line string) string {
	return fmt.Sprintf("%04x%s", len(line)+4, line)
}

func advertisement(lines ...string) string {
	b := strings.Builder{}
	b.WriteString(pkt(header + "\n"))
	b.WriteString("0000")
	for _, l := range lines {
		b.WriteString(pkt(l))
	}
	b.WriteString("0000")
	return b.String()
}

func serve(t *testing.T, body string) string {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", contentType)
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(server.Close)
	return server.URL
}

func TestFetch_returnsRefs(t *testing.T) {
	refs, err := Fetch(
		serve(
			t,
			advertisement(
				hash1+" HEAD\000multi_ack symref=HEAD:refs/heads/master\n",
				hash1+" refs/heads/master\n",
				hash2+" refs/tags/v1.0.0\n",
			),
		),
	)
	require.NoError(t, err)
	assert.Equal(
		t,
		map[string]string{
			"HEAD":              hash1,
			"refs/heads/master": hash1,
			"refs/tags/v1.0.0":  hash2,
		},
		refs,
	)
}

func TestFetch_tagsOnly(t *testing.T) {
	refs, err := Fetch(
		serve(
			t,
			advertisement(hash1+" HEAD\000multi_ack\n", hash1+" refs/heads/master\n", hash2+" refs/tags/v1.0.0\n"),
		),
		TagsOnly(),
	)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"refs/tags/v1.0.0": hash2}, refs)
}

func TestFetch_usesPeeledHashForAnnotatedTags(t *testing.T) {
	refs, err := Fetch(
		serve(
			t,
			advertisement(
				hash1+" HEAD\000multi_ack\n",
				hash2+" refs/tags/v1.0.0\n",
				hash3+" refs/tags/v1.0.0^{}\n",
				hash1+" refs/tags/v0.9.0\n",
			),
		),
	)
	require.NoError(t, err)
	assert.Equal(
		t,
		map[string]string{
			"HEAD":             hash1,
			"refs/tags/v1.0.0": hash3,
			"refs/tags/v0.9.0": hash1,
		},
		refs,
	)
}

func TestFetch_emptyRepository(t *testing.T) {
	refs, err := Fetch(
		serve(t, advertisement("0000000000000000000000000000000000000000 capabilities^{}\000multi_ack\n")),
	)
	require.NoError(t, err)
	assert.Empty(t, refs)
}

func TestFetch_buildsRefsURL(t *testing.T) {
	tests := []struct {
		name      string
		suffix    string
		wantPath  string
		wantQuery string
	}{
		{"plain", "/repo.git", "/repo.git/info/refs", "service=git-upload-pack"},
		{"trailing slash", "/repo.git/", "/repo.git/info/refs", "service=git-upload-pack"},
		{"query string", "/repo?x=1", "/repo/info/refs", "service=git-upload-pack&x=1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotPath, gotQuery string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				gotPath = r.URL.Path
				gotQuery = r.URL.RawQuery
				w.Header().Set("Content-Type", contentType)
				_, _ = io.WriteString(w, advertisement())
			}))
			defer server.Close()

			_, err := Fetch(server.URL + tt.suffix)
			require.NoError(t, err)
			assert.Equal(t, tt.wantPath, gotPath)
			assert.Equal(t, tt.wantQuery, gotQuery)
		})
	}
}

type closeTracker struct {
	io.ReadCloser
	closed bool
}

func (c *closeTracker) Close() error {
	c.closed = true
	return c.ReadCloser.Close()
}

type trackingTransport struct {
	bodies []*closeTracker
}

func (t *trackingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	res, err := http.DefaultTransport.RoundTrip(req)
	if err != nil {
		return nil, err
	}
	tracker := &closeTracker{ReadCloser: res.Body}
	t.bodies = append(t.bodies, tracker)
	res.Body = tracker
	return res, nil
}

func TestFetch_closesBodyOnError(t *testing.T) {
	tests := []struct {
		name        string
		status      int
		contentType string
	}{
		{"bad status", http.StatusNotFound, contentType},
		{"bad content type", http.StatusOK, "text/html"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tt.contentType)
				w.WriteHeader(tt.status)
				_, _ = io.WriteString(w, "nope")
			}))
			defer server.Close()

			transport := &trackingTransport{}
			_, err := Fetch(server.URL, HttpClient(&http.Client{Transport: transport}))
			require.Error(t, err)
			require.Len(t, transport.bodies, 1)
			assert.True(t, transport.bodies[0].closed)
		})
	}
}

func TestFetch_rejectsMalformedResponses(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{"length 0001", "0001"},
		{"length 0003", "0003"},
		{"length over maximum", "fff1"},
		{"non-hex length", "zzzz"},
		{"empty ref line", advertisement("")},
		{"ref line with no space", advertisement(hash1 + "\n")},
		{"short hash", advertisement("abc123 refs/tags/v1.0.0\n")},
		{"non-hex hash", advertisement("--upload-pack=touch${IFS}/tmp/pwn;xxxxxxx refs/tags/v1.0.0\n")},
		{"uppercase hash", advertisement(strings.Repeat("A", 40) + " refs/tags/v1.0.0\n")},
		{"empty ref name", advertisement(hash1 + " \n")},
		{"ref outside refs/", advertisement(hash1 + " tags/v1.0.0\n")},
		{"bare refs/", advertisement(hash1 + " refs/\n")},
		{"ref with dot-dot", advertisement(hash1 + " refs/tags/../../etc\n")},
		{"ref with control character", advertisement(hash1 + " refs/tags/v1\x1b[31m\n")},
		{"truncated", advertisement()[:20]},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := Fetch(serve(t, tt.body))
			assert.Error(t, err)
		})
	}
}

func TestFetch_acceptsSHA256Hashes(t *testing.T) {
	hash := strings.Repeat("ab", 32)
	refs, err := Fetch(serve(t, advertisement(hash+" refs/tags/v1.0.0\n")))
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"refs/tags/v1.0.0": hash}, refs)
}

func TestFetch_limitsResponseSize(t *testing.T) {
	body := advertisement(hash1+" refs/heads/master\n", hash2+" refs/tags/v1.0.0\n")

	_, err := Fetch(serve(t, body), MaxResponseSize(int64(len(body)-1)))
	require.ErrorIs(t, err, ErrResponseTooLarge)

	refs, err := Fetch(serve(t, body), MaxResponseSize(int64(len(body))))
	require.NoError(t, err)
	assert.Len(t, refs, 2)
}
