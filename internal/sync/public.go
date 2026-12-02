package sync

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// Visibility is what a probe learnt about who can read a remote.
type Visibility int

const (
	// NotProbed: the remote is not an https URL or an SSH URL on a known
	// forge (a local path, file://, or SSH to another host), so it was not
	// checked.
	NotProbed Visibility = iota
	// Unknown: the probe could not tell (network error, unexpected status).
	Unknown
	// Private: the host refused an anonymous read.
	Private
	// Public: anyone can read the repository.
	Public
)

func (v Visibility) String() string {
	return [...]string{"not checked", "unknown", "private", "public"}[v]
}

// ProbeTimeout bounds the public-repository probe.
const ProbeTimeout = 10 * time.Second

// forges are the hosts whose SSH URLs are probed over https: they serve the
// same repository at https://<host>/<path>.
var forges = map[string]bool{"github.com": true, "gitlab.com": true, "bitbucket.org": true}

// scpLike matches git's scp-like SSH syntax, [user@]host:path.
var scpLike = regexp.MustCompile(`^(?:[^@/:]+@)?([^/:]+):([^/].*)$`)

// ProbeURL returns the URL an anonymous clone of remote would start with,
// https://<host>/<path>.git/info/refs?service=git-upload-pack, and false
// when remote is not probed: only https URLs, and SSH URLs on github.com,
// gitlab.com and bitbucket.org, are.
func ProbeURL(remote string) (string, bool) {
	var host, path string
	if m := scpLike.FindStringSubmatch(remote); m != nil && !strings.Contains(remote, "://") {
		host, path = m[1], m[2]
		if !forges[strings.ToLower(host)] {
			return "", false
		}
	} else {
		u, err := url.Parse(remote)
		if err != nil || u.Host == "" {
			return "", false
		}
		switch u.Scheme {
		case "https":
			host = u.Host // keeps a port
		case "ssh", "git+ssh", "ssh+git":
			host = u.Hostname()
			if !forges[strings.ToLower(host)] {
				return "", false
			}
		default:
			return "", false
		}
		path = u.Path
	}
	path = strings.Trim(path, "/")
	if path == "" {
		return "", false
	}
	if !strings.HasSuffix(path, ".git") {
		path += ".git"
	}
	return "https://" + host + "/" + path + "/info/refs?service=git-upload-pack", true
}

// ProbeResult is what Probe found.
type ProbeResult struct {
	Visibility Visibility
	URL        string // the URL probed; "" when NotProbed
	Err        error  // why the visibility is Unknown
}

// Probe asks the host whether remote can be read without credentials, with
// an unauthenticated GET of its ProbeURL. 200 means public; 401, 403 and 404
// mean private (hosts answer 404 for a private repository to anyone not
// allowed to see it). A network error or another status is Unknown. client
// nil means http.DefaultClient; the request is bounded by ProbeTimeout.
func Probe(ctx context.Context, client *http.Client, remote string) ProbeResult {
	probe, ok := ProbeURL(remote)
	if !ok {
		return ProbeResult{Visibility: NotProbed}
	}
	res := ProbeResult{URL: probe, Visibility: Unknown}
	if client == nil {
		client = http.DefaultClient
	}
	ctx, cancel := context.WithTimeout(ctx, ProbeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, probe, nil)
	if err != nil {
		res.Err = err
		return res
	}
	// Smart HTTP servers answer git clients; no credentials are sent.
	req.Header.Set("User-Agent", "git/2 skein")
	resp, err := client.Do(req)
	if err != nil {
		res.Err = err
		return res
	}
	resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		res.Visibility = Public
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
		res.Visibility = Private
	default:
		res.Err = fmt.Errorf("unexpected status %s", resp.Status)
	}
	return res
}
