// Package docker is a thin client of the Docker Engine API over a unix socket.
// It covers only what the core needs and speaks one pinned API version, so
// the socket proxy and the client agree on every path.
package docker

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/events"
	"github.com/moby/moby/api/types/network"
	"github.com/moby/moby/api/types/volume"
)

// APIVersion is the Engine API version the core speaks: Docker 26 and newer: volume subpaths.
const APIVersion = "1.45"

// ErrNotFound means Docker answered 404.
var ErrNotFound = errors.New("docker: not found")

// Error is an answer of Docker other than success.
type Error struct {
	Status  int
	Message string
}

func (e *Error) Error() string { return fmt.Sprintf("docker: HTTP %d: %s", e.Status, e.Message) }

// Is makes errors.Is(err, ErrNotFound) true for 404 answers.
func (e *Error) Is(target error) bool {
	return target == ErrNotFound && e.Status == http.StatusNotFound
}

// Client talks to the Engine API.
type Client struct {
	http *http.Client
	// stream has no overall timeout: event streams and pulls run long.
	stream *http.Client
}

// New returns a client for an address such as unix:///run/alterme/proxy/docker.sock.
func New(addr string) (*Client, error) {
	path, ok := strings.CutPrefix(addr, "unix://")
	if !ok || path == "" {
		return nil, fmt.Errorf("docker: address %q: only unix:// is supported", addr)
	}
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", path)
		},
		MaxIdleConns:    4,
		IdleConnTimeout: 30 * time.Second,
	}
	return &Client{
		http:   &http.Client{Transport: tr, Timeout: 60 * time.Second},
		stream: &http.Client{Transport: tr},
	}, nil
}

func (c *Client) do(ctx context.Context, hc *http.Client, method, path string, query url.Values, body any) (*http.Response, error) {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		rd = bytes.NewReader(b)
	}
	u := "http://docker/v" + APIVersion + path
	if len(query) > 0 {
		u += "?" + query.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rd)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := hc.Do(req)
	if err != nil {
		return nil, fmt.Errorf("docker: %s %s: %w", method, path, err)
	}
	// 304: the container is already in the state asked for.
	if resp.StatusCode >= 300 && resp.StatusCode != http.StatusNotModified {
		defer func() { _ = resp.Body.Close() }()
		return nil, readError(resp)
	}
	return resp, nil
}

func readError(resp *http.Response) error {
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	var e struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(b, &e) != nil || e.Message == "" {
		e.Message = strings.TrimSpace(string(b))
	}
	return &Error{Status: resp.StatusCode, Message: e.Message}
}

// call sends a request and decodes a JSON answer into out, if out is not nil.
func (c *Client) call(ctx context.Context, method, path string, query url.Values, body, out any) error {
	resp, err := c.do(ctx, c.http, method, path, query, body)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if out == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("docker: %s %s: decode: %w", method, path, err)
	}
	return nil
}

// Ping checks that Docker answers.
func (c *Client) Ping(ctx context.Context) error {
	return c.call(ctx, http.MethodGet, "/_ping", nil, nil, nil)
}

// ImageExists reports whether the image is present locally.
func (c *Client) ImageExists(ctx context.Context, ref string) (bool, error) {
	err := c.call(ctx, http.MethodGet, "/images/"+ref+"/json", nil, nil, nil)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

// ImagePull pulls an image by digest and waits for the pull to finish.
func (c *Client) ImagePull(ctx context.Context, ref string) error {
	resp, err := c.do(ctx, c.stream, http.MethodPost, "/images/create", url.Values{"fromImage": {ref}}, nil)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	// Progress messages; a failure arrives as a message with "error".
	dec := json.NewDecoder(resp.Body)
	for {
		var m struct {
			Error       string `json:"error"`
			ErrorDetail struct {
				Message string `json:"message"`
			} `json:"errorDetail"`
		}
		if err := dec.Decode(&m); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return fmt.Errorf("docker: pull %s: %w", ref, err)
		}
		if m.Error != "" || m.ErrorDetail.Message != "" {
			msg := m.ErrorDetail.Message
			if msg == "" {
				msg = m.Error
			}
			return fmt.Errorf("docker: pull %s: %s", ref, msg)
		}
	}
}

// NetworkInspect returns a network by name or id.
func (c *Client) NetworkInspect(ctx context.Context, name string) (network.Inspect, error) {
	var n network.Inspect
	err := c.call(ctx, http.MethodGet, "/networks/"+url.PathEscape(name), nil, nil, &n)
	return n, err
}

// NetworkCreate creates a network.
func (c *Client) NetworkCreate(ctx context.Context, req network.CreateRequest) error {
	return c.call(ctx, http.MethodPost, "/networks/create", nil, req, nil)
}

// NetworkConnect connects a container to a network.
func (c *Client) NetworkConnect(ctx context.Context, name, containerName string) error {
	return c.call(ctx, http.MethodPost, "/networks/"+url.PathEscape(name)+"/connect", nil,
		network.ConnectRequest{Container: containerName}, nil)
}

// VolumeInspect returns a volume by name.
func (c *Client) VolumeInspect(ctx context.Context, name string) (volume.Volume, error) {
	var v volume.Volume
	err := c.call(ctx, http.MethodGet, "/volumes/"+url.PathEscape(name), nil, nil, &v)
	return v, err
}

// VolumeCreate creates a volume; an existing volume of that name is kept.
func (c *Client) VolumeCreate(ctx context.Context, req volume.CreateRequest) error {
	return c.call(ctx, http.MethodPost, "/volumes/create", nil, req, nil)
}

// LabelFilters is the "filters" query value matching every label given.
func LabelFilters(labels map[string]string) string {
	f := map[string]map[string]bool{"label": {}}
	for k, v := range labels {
		f["label"][k+"="+v] = true
	}
	b, _ := json.Marshal(f)
	return string(b)
}

// ContainerList lists containers, stopped ones too, that carry every label given.
func (c *Client) ContainerList(ctx context.Context, labels map[string]string) ([]container.Summary, error) {
	var out []container.Summary
	q := url.Values{"all": {"1"}, "filters": {LabelFilters(labels)}}
	err := c.call(ctx, http.MethodGet, "/containers/json", q, nil, &out)
	return out, err
}

// ContainerInspect returns a container by name or id.
func (c *Client) ContainerInspect(ctx context.Context, name string) (container.InspectResponse, error) {
	var out container.InspectResponse
	err := c.call(ctx, http.MethodGet, "/containers/"+url.PathEscape(name)+"/json", nil, nil, &out)
	return out, err
}

// ContainerCreate creates a container and returns its id.
func (c *Client) ContainerCreate(ctx context.Context, name string, req container.CreateRequest) (string, error) {
	var out container.CreateResponse
	err := c.call(ctx, http.MethodPost, "/containers/create", url.Values{"name": {name}}, req, &out)
	return out.ID, err
}

// ContainerStart starts a container.
func (c *Client) ContainerStart(ctx context.Context, name string) error {
	return c.call(ctx, http.MethodPost, "/containers/"+url.PathEscape(name)+"/start", nil, nil, nil)
}

// ContainerStop stops a container, killing it after timeout.
func (c *Client) ContainerStop(ctx context.Context, name string, timeout time.Duration) error {
	q := url.Values{"t": {strconv.Itoa(int(timeout.Seconds()))}}
	return c.call(ctx, http.MethodPost, "/containers/"+url.PathEscape(name)+"/stop", q, nil, nil)
}

// ContainerWait waits for a container to stop and returns its exit code.
func (c *Client) ContainerWait(ctx context.Context, name string) (int64, error) {
	resp, err := c.do(ctx, c.stream, http.MethodPost, "/containers/"+url.PathEscape(name)+"/wait", nil, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	var out container.WaitResponse
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return 0, fmt.Errorf("docker: wait %s: %w", name, err)
	}
	if out.Error != nil && out.Error.Message != "" {
		return out.StatusCode, fmt.Errorf("docker: wait %s: %s", name, out.Error.Message)
	}
	return out.StatusCode, nil
}

// ContainerRemove removes a container, stopping it first if force is set.
func (c *Client) ContainerRemove(ctx context.Context, name string, force bool) error {
	q := url.Values{}
	if force {
		q.Set("force", "1")
	}
	return c.call(ctx, http.MethodDelete, "/containers/"+url.PathEscape(name), q, nil, nil)
}

// Events streams container events of containers with every label given until
// ctx ends or the stream breaks. It returns the error that ended the stream.
func (c *Client) Events(ctx context.Context, labels map[string]string, fn func(events.Message)) error {
	f := map[string]map[string]bool{"type": {"container": true}, "label": {}}
	for k, v := range labels {
		f["label"][k+"="+v] = true
	}
	b, _ := json.Marshal(f)
	resp, err := c.do(ctx, c.stream, http.MethodGet, "/events", url.Values{"filters": {string(b)}}, nil)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	dec := json.NewDecoder(bufio.NewReader(resp.Body))
	for {
		var m events.Message
		if err := dec.Decode(&m); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("docker: events: %w", err)
		}
		fn(m)
	}
}

// VolumeRemove removes a volume.
func (c *Client) VolumeRemove(ctx context.Context, name string) error {
	return c.call(ctx, http.MethodDelete, "/volumes/"+url.PathEscape(name), nil, nil, nil)
}

// ImageUser returns the user an image runs as, from its configuration.
func (c *Client) ImageUser(ctx context.Context, ref string) (string, error) {
	var out struct {
		Config struct{ User string }
	}
	err := c.call(ctx, http.MethodGet, "/images/"+ref+"/json", nil, nil, &out)
	return out.Config.User, err
}

// ContainerRestart restarts a container, killing it after timeout.
func (c *Client) ContainerRestart(ctx context.Context, name string, timeout time.Duration) error {
	q := url.Values{"t": {strconv.Itoa(int(timeout.Seconds()))}}
	return c.call(ctx, http.MethodPost, "/containers/"+url.PathEscape(name)+"/restart", q, nil, nil)
}

// maxFile is the largest file ContainerFile reads.
const maxFile = 1 << 20

// ContainerFile reads one regular file out of a container.
func (c *Client) ContainerFile(ctx context.Context, name, path string) ([]byte, error) {
	resp, err := c.do(ctx, c.stream, http.MethodGet, "/containers/"+url.PathEscape(name)+"/archive",
		url.Values{"path": {path}}, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	tr := tar.NewReader(resp.Body)
	h, err := tr.Next()
	if err != nil {
		return nil, fmt.Errorf("docker: archive %s: %w", path, err)
	}
	if h.Typeflag != tar.TypeReg {
		return nil, fmt.Errorf("docker: archive %s: not a regular file", path)
	}
	b, err := io.ReadAll(io.LimitReader(tr, maxFile+1))
	if err != nil {
		return nil, fmt.Errorf("docker: archive %s: %w", path, err)
	}
	if len(b) > maxFile {
		return nil, fmt.Errorf("docker: archive %s: larger than %d bytes", path, maxFile)
	}
	return b, nil
}

// ContainerLogs returns the last lines of stdout and stderr of a container
// started without a terminal.
func (c *Client) ContainerLogs(ctx context.Context, name string, tail int) ([]byte, error) {
	q := url.Values{"stdout": {"1"}, "stderr": {"1"}, "tail": {strconv.Itoa(tail)}}
	resp, err := c.do(ctx, c.stream, http.MethodGet, "/containers/"+url.PathEscape(name)+"/logs", q, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	// Frames: a byte of stream, three zero bytes, a big-endian length, the data.
	var out bytes.Buffer
	rd := bufio.NewReader(io.LimitReader(resp.Body, 8<<20))
	head := make([]byte, 8)
	for {
		if _, err := io.ReadFull(rd, head); err != nil {
			if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
				return out.Bytes(), nil
			}
			return nil, fmt.Errorf("docker: logs %s: %w", name, err)
		}
		n := int64(binary.BigEndian.Uint32(head[4:]))
		if _, err := io.CopyN(&out, rd, n); err != nil {
			return out.Bytes(), nil
		}
	}
}
