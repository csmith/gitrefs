package gitrefs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	neturl "net/url"
	"strconv"
	"strings"
)

const (
	refsPath    = "info/refs"
	service     = "git-upload-pack"
	contentType = "application/x-git-upload-pack-advertisement"
	header      = "# service=git-upload-pack"
	tagPrefix   = "refs/tags/"
	peelSuffix  = "^{}"

	// DefaultMaxResponseSize is the default limit on the size of the ref
	// advertisement read by Fetch. See MaxResponseSize.
	DefaultMaxResponseSize = 64 * 1024 * 1024

	maxPktLineLength = 65520
)

// ErrResponseTooLarge is returned by Fetch if the server's response exceeds the maximum size.
var ErrResponseTooLarge = errors.New("response exceeds maximum size")

type auth struct {
	Username string
	Password string
}

type opts struct {
	ctx             context.Context
	client          *http.Client
	tagsOnly        bool
	auth            *auth
	maxResponseSize int64
}

type Option func(*opts)

func HttpClient(client *http.Client) Option {
	return func(o *opts) {
		o.client = client
	}
}

func TagsOnly() Option {
	return func(o *opts) {
		o.tagsOnly = true
	}
}

func WithContext(ctx context.Context) Option {
	return func(o *opts) {
		o.ctx = ctx
	}
}

func WithAuth(username string, password string) Option {
	return func(o *opts) {
		o.auth = &auth{
			Username: username,
			Password: password,
		}
	}
}

// MaxResponseSize limits how many bytes of the (decompressed) response will be
// read before Fetch gives up with ErrResponseTooLarge. Defaults to
// DefaultMaxResponseSize.
func MaxResponseSize(bytes int64) Option {
	return func(o *opts) {
		o.maxResponseSize = bytes
	}
}

// Fetch retrieves a list of all refs from the remote repository at the given url.
// The returned map is keyed by ref name, with the hash of the object the ref
// points to. For annotated tags, this is the hash of the tagged commit rather
// than the tag object.
func Fetch(url string, options ...Option) (map[string]string, error) {
	o := &opts{
		ctx:             context.Background(),
		client:          http.DefaultClient,
		tagsOnly:        false,
		maxResponseSize: DefaultMaxResponseSize,
	}

	for i := range options {
		options[i](o)
	}

	target, err := refsURL(url)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(o.ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, err
	}

	if o.auth != nil {
		req.SetBasicAuth(o.auth.Username, o.auth.Password)
	}

	res, err := o.client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Body.Close() }()

	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected response code: %d", res.StatusCode)
	}

	if ct := res.Header.Get("Content-Type"); ct != contentType {
		return nil, fmt.Errorf("unexpected content type: %s", ct)
	}

	return parseRefs(&limitedReader{r: res.Body, n: o.maxResponseSize}, o.tagsOnly)
}

func refsURL(repo string) (string, error) {
	u, err := neturl.Parse(repo)
	if err != nil {
		return "", err
	}

	u.Path = strings.TrimSuffix(u.Path, "/") + "/" + refsPath
	u.RawPath = ""
	q := u.Query()
	q.Set("service", service)
	u.RawQuery = q.Encode()
	return u.String(), nil
}

func parseRefs(reader io.Reader, tagsOnly bool) (map[string]string, error) {
	refs := make(map[string]string)
	peeled := make(map[string]string)
	body := false
	for {
		line, flush, err := readPktLine(reader)
		if err != nil {
			return nil, fmt.Errorf("unable to decode pkt-line: %w", err)
		}

		if flush {
			if !body {
				body = true
				continue
			}

			for ref, hash := range peeled {
				if _, ok := refs[ref]; ok {
					refs[ref] = hash
				}
			}
			return refs, nil
		}

		if !body {
			if strings.TrimSpace(string(line)) != header {
				return nil, fmt.Errorf("invalid header received: %q", line)
			}
			continue
		}

		ref, hash, isPeeled, err := parseRefLine(line)
		if err != nil {
			return nil, err
		}

		if ref == "" || (tagsOnly && !strings.HasPrefix(ref, tagPrefix)) {
			continue
		}

		if isPeeled {
			peeled[ref] = hash
		} else {
			refs[ref] = hash
		}
	}
}

// parseRefLine returns an empty ref for lines that don't describe a ref.
func parseRefLine(line []byte) (ref, hash string, isPeeled bool, err error) {
	parts := strings.SplitN(string(line), " ", 2)
	if len(parts) != 2 {
		return "", "", false, fmt.Errorf("invalid ref line received: %q", line)
	}

	hash = parts[0]
	ref = strings.TrimSpace(strings.SplitN(parts[1], "\000", 2)[0])
	if ref == "capabilities^{}" {
		// Sent in place of refs by an empty repository
		return "", "", false, nil
	}

	if !validHash(hash) {
		return "", "", false, fmt.Errorf("invalid object id received: %q", hash)
	}

	isPeeled = strings.HasSuffix(ref, peelSuffix)
	ref = strings.TrimSuffix(ref, peelSuffix)
	if !validRefName(ref) {
		return "", "", false, fmt.Errorf("invalid ref name received: %q", ref)
	}

	return ref, hash, isPeeled, nil
}

func validHash(hash string) bool {
	if len(hash) != 40 && len(hash) != 64 {
		return false
	}
	for _, c := range hash {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func validRefName(ref string) bool {
	if ref != "HEAD" && (!strings.HasPrefix(ref, "refs/") || len(ref) == len("refs/")) {
		return false
	}
	if strings.Contains(ref, "..") {
		return false
	}
	for _, c := range ref {
		if c < 0x20 || c == 0x7f {
			return false
		}
	}
	return true
}

func readPktLine(reader io.Reader) ([]byte, bool, error) {
	lengthHex := make([]byte, 4)
	if _, err := io.ReadFull(reader, lengthHex); err != nil {
		return nil, false, err
	}

	length, err := strconv.ParseUint(string(lengthHex), 16, 16)
	if err != nil {
		return nil, false, err
	}

	if length == 0 {
		// "Flush" packet
		return nil, true, nil
	}

	if length < 4 || length > maxPktLineLength {
		return nil, false, fmt.Errorf("invalid pkt-line length: %d", length)
	}

	line := make([]byte, length-4)
	if _, err := io.ReadFull(reader, line); err != nil {
		return nil, false, err
	}

	return line, false, nil
}

// limitedReader is like io.LimitedReader, but returns ErrResponseTooLarge
// instead of EOF when the limit is reached.
type limitedReader struct {
	r io.Reader
	n int64
}

func (l *limitedReader) Read(p []byte) (int, error) {
	if l.n <= 0 {
		return 0, ErrResponseTooLarge
	}
	if int64(len(p)) > l.n {
		p = p[:l.n]
	}
	n, err := l.r.Read(p)
	l.n -= int64(n)
	return n, err
}
