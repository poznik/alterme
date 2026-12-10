// Package dockerproxy is the Docker socket proxy of an installation. The core
// reaches Docker only through it. It lets through a short list of Engine API
// calls, reads the body of every create, and acts only on objects labelled
// with its installation. A compromised core can then start containers of its
// own installation, but not a privileged one, not one with a host directory,
// and not touch anything else on the host.
package dockerproxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"
)

// Labels every object of an installation carries.
const (
	LabelInstall   = "alterme.install"
	LabelRole      = "alterme.role"
	LabelComponent = "alterme.component"
	LabelSpec      = "alterme.spec"
)

const maxBody = 1 << 20

// Proxy is the HTTP handler of the proxy.
type Proxy struct {
	install  string
	upstream *http.Client
	rp       *httputil.ReverseProxy
	logger   *slog.Logger
}

// New returns a proxy for the installation, forwarding to the Docker socket
// at dockerSocket.
func New(install, dockerSocket string, logger *slog.Logger) *Proxy {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", dockerSocket)
		},
		MaxIdleConns:    8,
		IdleConnTimeout: 30 * time.Second,
	}
	p := &Proxy{
		install:  install,
		upstream: &http.Client{Transport: tr, Timeout: 30 * time.Second},
		logger:   logger,
	}
	p.rp = &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.Out.URL.Scheme = "http"
			r.Out.URL.Host = "docker"
			r.Out.Host = "docker"
		},
		Transport:     tr,
		FlushInterval: -1, // event streams and pull progress go out at once
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if r.Context().Err() == nil {
				logger.Warn("docker unreachable", "path", r.URL.Path, "err", err)
			}
			deny(w, http.StatusBadGateway, "Docker недоступен")
		},
	}
	return p
}

var (
	versionPrefix = regexp.MustCompile(`^/v1\.[0-9]+/`)
	objName       = `([A-Za-z0-9][A-Za-z0-9_.-]*)`
	containerOp   = regexp.MustCompile(`^/containers/` + objName + `/(json|start|stop|restart|kill|wait|logs|archive)$`)
	containerObj  = regexp.MustCompile(`^/containers/` + objName + `$`)
	networkObj    = regexp.MustCompile(`^/networks/` + objName + `$`)
	networkOp     = regexp.MustCompile(`^/networks/` + objName + `/connect$`)
	volumeObj     = regexp.MustCompile(`^/volumes/` + objName + `$`)
	imageObj      = regexp.MustCompile(`^/images/(.+)/json$`)
)

// denial is a refusal with an HTTP status and a message.
type denial struct {
	status int
	msg    string
}

func (d *denial) Error() string { return d.msg }

func forbid(format string, args ...any) error {
	return &denial{http.StatusForbidden, fmt.Sprintf(format, args...)}
}

func deny(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"message": "alterme proxy: " + msg})
}

// ServeHTTP checks a request and forwards it to Docker or refuses it.
func (p *Proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Encoded slashes or dots in the path could make Docker see a different
	// path than the one checked here.
	if r.URL.RawPath != "" || strings.Contains(r.URL.Path, "..") {
		deny(w, http.StatusForbidden, "путь не разрешён")
		return
	}
	path := r.URL.Path
	if loc := versionPrefix.FindStringIndex(path); loc != nil {
		path = "/" + path[loc[1]:]
	}
	err := p.check(r, path)
	if err != nil {
		var d *denial
		if errors.As(err, &d) {
			if d.status == http.StatusForbidden {
				p.logger.Warn("docker call refused", "method", r.Method, "path", r.URL.Path, "reason", d.msg)
			}
			deny(w, d.status, d.msg)
			return
		}
		if errors.Is(err, errNotFound) {
			deny(w, http.StatusNotFound, "нет такого объекта")
			return
		}
		p.logger.Warn("docker check failed", "path", r.URL.Path, "err", err)
		deny(w, http.StatusBadGateway, "Docker недоступен")
		return
	}
	p.rp.ServeHTTP(w, r)
}

// check decides on a request and may rewrite its query or body.
func (p *Proxy) check(r *http.Request, path string) error {
	q := r.URL.Query()
	switch {
	case r.Method == http.MethodGet && (path == "/_ping" || path == "/version"):
		return onlyParams(q)
	case r.Method == http.MethodHead && path == "/_ping":
		return nil

	case r.Method == http.MethodPost && path == "/images/create":
		if err := onlyParams(q, "fromImage", "platform"); err != nil {
			return err
		}
		if !strings.Contains(q.Get("fromImage"), "@sha256:") {
			return forbid("образ скачивается только по хешу")
		}
		return nil
	case r.Method == http.MethodGet && imageObj.MatchString(path):
		return onlyParams(q)

	case r.Method == http.MethodPost && path == "/networks/create":
		return p.rewriteBody(r, p.checkNetworkCreate)
	case r.Method == http.MethodGet && networkObj.MatchString(path):
		if err := onlyParams(q, "verbose", "scope"); err != nil {
			return err
		}
		return p.ownNetwork(r.Context(), networkObj.FindStringSubmatch(path)[1])
	case r.Method == http.MethodPost && networkOp.MatchString(path):
		if err := onlyParams(q); err != nil {
			return err
		}
		if err := p.ownNetwork(r.Context(), networkOp.FindStringSubmatch(path)[1]); err != nil {
			return err
		}
		return p.rewriteBody(r, p.checkNetworkConnect(r.Context()))

	case r.Method == http.MethodPost && path == "/volumes/create":
		return p.rewriteBody(r, p.checkVolumeCreate)
	case r.Method == http.MethodGet && volumeObj.MatchString(path):
		if err := onlyParams(q); err != nil {
			return err
		}
		return p.ownVolume(r.Context(), volumeObj.FindStringSubmatch(path)[1])
	case r.Method == http.MethodDelete && volumeObj.MatchString(path):
		if err := onlyParams(q); err != nil {
			return err
		}
		return p.ownVolume(r.Context(), volumeObj.FindStringSubmatch(path)[1])

	case r.Method == http.MethodGet && path == "/containers/json":
		if err := onlyParams(q, "all", "filters", "limit", "size"); err != nil {
			return err
		}
		return p.addLabelFilter(r, q)
	case r.Method == http.MethodGet && path == "/events":
		if err := onlyParams(q, "since", "until", "filters"); err != nil {
			return err
		}
		return p.addLabelFilter(r, q)
	case r.Method == http.MethodPost && path == "/containers/create":
		if err := onlyParams(q, "name", "platform"); err != nil {
			return err
		}
		if name := q.Get("name"); !p.ownName(name) {
			return forbid("имя контейнера %q — не этой установки", name)
		}
		return p.rewriteBody(r, p.checkContainerCreate)
	case containerOp.MatchString(path):
		m := containerOp.FindStringSubmatch(path)
		if err := containerOpParams(r.Method, m[2], q); err != nil {
			return err
		}
		if m[2] == "archive" {
			// Reading a file of an image: the container was created, never run.
			return p.ownIdleContainer(r.Context(), m[1])
		}
		return p.ownContainer(r.Context(), m[1])
	case r.Method == http.MethodDelete && containerObj.MatchString(path):
		if err := onlyParams(q, "force"); err != nil {
			return err
		}
		return p.ownContainer(r.Context(), containerObj.FindStringSubmatch(path)[1])
	}
	return forbid("%s %s не разрешён", r.Method, path)
}

func containerOpParams(method, op string, q url.Values) error {
	switch {
	case method == http.MethodGet && op == "json":
		return onlyParams(q, "size")
	case method == http.MethodPost && op == "start":
		return onlyParams(q)
	case method == http.MethodPost && (op == "stop" || op == "restart"):
		return onlyParams(q, "t", "signal")
	case method == http.MethodPost && op == "kill":
		return onlyParams(q, "signal")
	case method == http.MethodPost && op == "wait":
		return onlyParams(q, "condition")
	case method == http.MethodGet && op == "logs":
		return onlyParams(q, "stdout", "stderr", "tail", "timestamps")
	case method == http.MethodGet && op == "archive":
		if err := onlyParams(q, "path"); err != nil {
			return err
		}
		if q.Get("path") != ManifestPath {
			return forbid("из контейнера читается только %s", ManifestPath)
		}
		return nil
	}
	return forbid("%s %s не разрешён", method, op)
}

func onlyParams(q url.Values, allowed ...string) error {
	for k := range q {
		ok := false
		for _, a := range allowed {
			if k == a {
				ok = true
				break
			}
		}
		if !ok {
			return forbid("параметр %q не разрешён", k)
		}
	}
	return nil
}

func (p *Proxy) ownName(name string) bool {
	return strings.HasPrefix(name, p.install+"-") && len(name) > len(p.install)+1 && nameRe.MatchString(name)
}

func (p *Proxy) ownNetworkName(name string) bool { return name == p.install || p.ownName(name) }

// addLabelFilter adds the installation label to the "filters" query value, so
// lists and events show only this installation.
func (p *Proxy) addLabelFilter(r *http.Request, q url.Values) error {
	filters := map[string]json.RawMessage{}
	if s := q.Get("filters"); s != "" {
		if err := json.Unmarshal([]byte(s), &filters); err != nil {
			return &denial{http.StatusBadRequest, "фильтры не разобраны"}
		}
	}
	labels := map[string]bool{}
	if raw, ok := filters["label"]; ok {
		// Docker accepts {"label": {"k=v": true}} and the older {"label": ["k=v"]}.
		if err := json.Unmarshal(raw, &labels); err != nil {
			var list []string
			if err := json.Unmarshal(raw, &list); err != nil {
				return &denial{http.StatusBadRequest, "фильтр меток не разобран"}
			}
			for _, l := range list {
				labels[l] = true
			}
		}
	}
	labels[LabelInstall+"="+p.install] = true
	filters["label"], _ = json.Marshal(labels)
	b, _ := json.Marshal(filters)
	q.Set("filters", string(b))
	r.URL.RawQuery = q.Encode()
	return nil
}

// rewriteBody decodes a JSON body strictly, lets check inspect it and
// forwards the re-encoded value, so Docker receives exactly what was checked.
func (p *Proxy) rewriteBody(r *http.Request, check func(dec *json.Decoder) (any, error)) error {
	b, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	_ = r.Body.Close()
	if err != nil {
		return &denial{http.StatusBadRequest, "тело не прочитано"}
	}
	if len(b) > maxBody {
		return &denial{http.StatusRequestEntityTooLarge, "тело слишком большое"}
	}
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.DisallowUnknownFields()
	v, err := check(dec)
	if err != nil {
		return err
	}
	out, err := json.Marshal(v)
	if err != nil {
		return err
	}
	r.Body = io.NopCloser(bytes.NewReader(out))
	r.ContentLength = int64(len(out))
	r.Header.Set("Content-Type", "application/json")
	r.Header.Del("Transfer-Encoding")
	r.TransferEncoding = nil
	return nil
}

func decodeStrict(dec *json.Decoder, v any) error {
	if err := dec.Decode(v); err != nil {
		return forbid("тело не разобрано: %v", err)
	}
	if dec.More() {
		return forbid("лишнее после тела")
	}
	return nil
}

var errNotFound = errors.New("not found")

// labelsOf asks Docker for the labels of an object.
func (p *Proxy) labelsOf(ctx context.Context, path string, labels func([]byte) (map[string]string, error)) (map[string]string, error) {
	b, err := p.inspect(ctx, path)
	if err != nil {
		return nil, err
	}
	return labels(b)
}

// inspect asks Docker for an object.
func (p *Proxy) inspect(ctx context.Context, path string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://docker"+path, nil)
	if err != nil {
		return nil, err
	}
	resp, err := p.upstream.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode == http.StatusNotFound {
		return nil, errNotFound
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("inspect %s: HTTP %d", path, resp.StatusCode)
	}
	return io.ReadAll(io.LimitReader(resp.Body, 4<<20))
}

func (p *Proxy) owned(ctx context.Context, kind, path string, labels func([]byte) (map[string]string, error)) error {
	l, err := p.labelsOf(ctx, path, labels)
	if err != nil {
		return err
	}
	if l[LabelInstall] != p.install {
		return forbid("%s не этой установки", kind)
	}
	return nil
}

// ManifestPath is the only file the core may read out of a container.
const ManifestPath = "/alterme/manifest.yaml"

// ownIdleContainer passes a container of this installation that has never run.
func (p *Proxy) ownIdleContainer(ctx context.Context, id string) error {
	b, err := p.inspect(ctx, "/containers/"+id+"/json")
	if err != nil {
		return err
	}
	var c struct {
		Config struct{ Labels map[string]string }
		State  struct{ Status string }
	}
	if err := json.Unmarshal(b, &c); err != nil {
		return err
	}
	if c.Config.Labels[LabelInstall] != p.install {
		return forbid("контейнер не этой установки")
	}
	if c.State.Status != "created" {
		return forbid("файлы читаются только из незапущенного контейнера")
	}
	return nil
}

func (p *Proxy) ownContainer(ctx context.Context, id string) error {
	return p.owned(ctx, "контейнер", "/containers/"+id+"/json", func(b []byte) (map[string]string, error) {
		var c struct {
			Config struct{ Labels map[string]string }
		}
		err := json.Unmarshal(b, &c)
		return c.Config.Labels, err
	})
}

func (p *Proxy) ownNetwork(ctx context.Context, id string) error {
	return p.owned(ctx, "сеть", "/networks/"+id, func(b []byte) (map[string]string, error) {
		var n struct{ Labels map[string]string }
		err := json.Unmarshal(b, &n)
		return n.Labels, err
	})
}

func (p *Proxy) ownVolume(ctx context.Context, name string) error {
	return p.owned(ctx, "том", "/volumes/"+name, func(b []byte) (map[string]string, error) {
		var v struct{ Labels map[string]string }
		err := json.Unmarshal(b, &v)
		return v.Labels, err
	})
}

// Serve listens on a unix socket at path until ctx ends. A stale socket file
// left by an earlier run is replaced.
func (p *Proxy) Serve(ctx context.Context, path string) error {
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("dockerproxy: remove stale socket: %w", err)
	}
	ln, err := net.Listen("unix", path)
	if err != nil {
		return fmt.Errorf("dockerproxy: listen: %w", err)
	}
	if err := os.Chmod(path, 0o660); err != nil {
		_ = ln.Close()
		return fmt.Errorf("dockerproxy: chmod socket: %w", err)
	}
	srv := &http.Server{Handler: p, ReadHeaderTimeout: 10 * time.Second}
	errc := make(chan error, 1)
	go func() { errc <- srv.Serve(ln) }()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// Event streams never end on their own: close what is left after the wait.
	if err := srv.Shutdown(shutdownCtx); err != nil {
		_ = srv.Close()
	}
	return nil
}
