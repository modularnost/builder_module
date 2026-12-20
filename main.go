// A panel module that builds a repository and runs it: clone, build the
// Dockerfile with BuildKit, push the image to a registry, create the service or
// move it to the new tag. It has no docker.sock; it asks the core for services
// (service:create) and BuildKit for images.
package main

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

var (
	moduleName = env("PANEL_MODULE_NAME", "builder")
	coreURL    = env("PANEL_CORE_URL", "http://panel:8080")
	dataDir    = env("DATA_DIR", "/data")
	buildkit   = env("BUILDKIT_ADDR", "tcp://buildkitd:1234")
	pushTo     = env("REGISTRY_PUSH", "registry:5000")  // what BuildKit pushes to, on the build network
	pullFrom   = env("REGISTRY_PULL", "127.0.0.1:5000") // what every node pulls from: localhost counts as secure
	entryPoint = env("TRAEFIK_ENTRYPOINT", "websecure")
	resolver   = env("TRAEFIK_RESOLVER", "le") // empty serves plain HTTP
)

const manifest = `{
  "contract": 4,
  "name": "builder",
  "version": "0.1.0",
  "contributions": [{"slot": "nav", "title": "Builder", "path": "/", "role": "admin"}],
  "permissions": {"required":["service:read", "service:create", "service:image:update"]}
}`

type App struct {
	ServiceID  string `json:"service_id,omitempty"`
	Name       string `json:"name"`
	Repo       string `json:"repo"`
	Branch     string `json:"branch"`
	Dockerfile string `json:"dockerfile"`
	Port       int    `json:"port"`
	Domain     string `json:"domain"`
	Tag        string `json:"tag"` // what runs now
}

var (
	nameRe   = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,40}$`)
	branchRe = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._/-]{0,100}$`)
	fileRe   = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._/-]{0,100}$`)
	hostRe   = regexp.MustCompile(`^[A-Za-z0-9.-]{0,253}$`)
)

func or(v, def string) string {
	if v = strings.TrimSpace(v); v != "" {
		return v
	}
	return def
}

func validRepo(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && u.Hostname() != "" &&
		u.User == nil && !strings.ContainsAny(raw, " \t\r\n?#\\")
}

func (a App) repoLabel() string {
	if !validRepo(a.Repo) {
		return "Update the repository URL in apps.json"
	}
	return a.Repo
}

// newApp checks what a form sent. Everything here ends up on a command line,
// in a path or in a Traefik rule, so it is held to a small alphabet.
func newApp(v map[string]string) (App, error) {
	a := App{
		Name: strings.TrimSpace(v["name"]), Repo: strings.TrimSpace(v["repo"]), Branch: or(v["branch"], "main"),
		Dockerfile: or(v["dockerfile"], "Dockerfile"), Domain: strings.TrimSpace(v["domain"]),
	}
	a.Port, _ = strconv.Atoi(or(v["port"], "8080"))
	switch {
	case !nameRe.MatchString(a.Name):
		return a, errors.New("name: lowercase letters, digits and dashes, up to 41")
	case !validRepo(a.Repo):
		return a, errors.New("repo: a public HTTPS URL without credentials, query or fragment")
	case !branchRe.MatchString(a.Branch):
		return a, errors.New("branch: letters, digits, dot, dash, underscore and slash")
	case !fileRe.MatchString(a.Dockerfile) || slices.Contains(strings.Split(a.Dockerfile, "/"), ".."):
		return a, errors.New("dockerfile: a path inside the repository")
	case a.Port < 1 || a.Port > 65535:
		return a, errors.New("port: 1 to 65535")
	case !hostRe.MatchString(a.Domain):
		return a, errors.New("domain: letters, digits, dots and dashes")
	}
	return a, nil
}

func serviceName(app string) string { return "app_" + app }

// labels are what routes a domain to the service; no domain, no Traefik.
func (a App) labels() map[string]string {
	if a.Domain == "" {
		return map[string]string{}
	}
	svc := serviceName(a.Name)
	router, lb := "traefik.http.routers."+svc, "traefik.http.services."+svc
	l := map[string]string{
		"traefik.enable":                 "true",
		router + ".rule":                 "Host(`" + a.Domain + "`)",
		router + ".entrypoints":          entryPoint,
		lb + ".loadbalancer.server.port": strconv.Itoa(a.Port),
	}
	if resolver != "" {
		l[router+".tls"] = "true"
		l[router+".tls.certresolver"] = resolver
	}
	return l
}

// build is the log and the outcome of one run. Only the last one of an app is kept.
type build struct {
	mu     sync.Mutex
	Status string // running | ok | failed
	log    bytes.Buffer
	notify func()
	last   time.Time
}

const (
	maxLog             = 100 << 10 // the tail the page shows; a document may be 1 MiB
	logRefreshInterval = 3 * time.Second
)

func (b *build) appendLog(p []byte) {
	if len(p) > maxLog {
		p = p[len(p)-maxLog:]
	}
	if excess := b.log.Len() + len(p) - maxLog; excess > 0 {
		b.log.Next(excess)
	}
	b.log.Write(p)
}

func (b *build) Write(p []byte) (int, error) {
	b.mu.Lock()
	b.appendLog(p)
	due := time.Since(b.last) >= logRefreshInterval
	if due {
		b.last = time.Now()
	}
	b.mu.Unlock()
	if due {
		b.notify()
	}
	return len(p), nil
}

func (b *build) text() string {
	b.mu.Lock()
	s := b.log.String()
	b.mu.Unlock()
	return strings.ToValidUTF8(s, "")
}

type server struct {
	mu      sync.Mutex
	apps    []App
	builds  map[string]*build
	active  int
	changes chan struct{}
}

const maxActiveBuilds = 2

func (s *server) load() error {
	s.builds = map[string]*build{}
	b, err := os.ReadFile(filepath.Join(dataDir, "apps.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return json.Unmarshal(b, &s.apps)
}

// save is called with s.mu held. The file is replaced, never half written.
func (s *server) save() error {
	b, _ := json.MarshalIndent(s.apps, "", "  ")
	tmp := filepath.Join(dataDir, "apps.json.tmp")
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(dataDir, "apps.json"))
}

func (s *server) app(name string) (App, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := slices.IndexFunc(s.apps, func(a App) bool { return a.Name == name })
	if i < 0 {
		return App{}, false
	}
	return s.apps[i], true
}

// --- who is asking ---

// creds are the module's name and token as the core told them. A token is
// believed only once the core accepted it: anything on the network can send a
// header, and the token is what signs who is looking.
var creds atomic.Pointer[[2]string]
var checkingCredentials atomic.Bool

func learn(r *http.Request) {
	name, token := r.Header.Get("X-Panel-Module"), r.Header.Get("X-Panel-Token")
	if name != moduleName || token == "" {
		return
	}
	if c := creds.Load(); c != nil && c[0] == name && hmac.Equal([]byte(c[1]), []byte(token)) {
		return
	}
	if !checkingCredentials.CompareAndSwap(false, true) {
		return
	}
	// Discovery must return the manifest before the panel can authorize our callback.
	go func() {
		defer checkingCredentials.Store(false)
		raw, status, err := coreCall(name, token, http.MethodGet, "/internal/self", nil)
		var self struct {
			ID       string
			Contract int
		}
		if err == nil && status == http.StatusOK && json.Unmarshal(raw, &self) == nil && self.ID == name && self.Contract == 4 {
			creds.Store(&[2]string{name, token})
		}
	}()
}

func sign(token, module, user, role string, unix int64) string {
	mac := hmac.New(sha256.New, []byte(token))
	fmt.Fprintf(mac, "v1\n%s\n%s\n%d\n%s", user, role, unix, module)
	return hex.EncodeToString(mac.Sum(nil))
}

// Only discovery can replace the verified credential. Page and action
// requests must present it along with a recent signed identity.
func admin(r *http.Request, now time.Time) bool {
	c := creds.Load()
	if c == nil || c[0] != moduleName || r.Header.Get("X-Panel-Module") != moduleName ||
		!hmac.Equal([]byte(c[1]), []byte(r.Header.Get("X-Panel-Token"))) {
		return false
	}
	ts, err := strconv.ParseInt(r.Header.Get("X-Panel-Time"), 10, 64)
	if err != nil || now.Sub(time.Unix(ts, 0)).Abs() > 5*time.Minute {
		return false
	}
	user, role := r.Header.Get("X-Panel-User"), r.Header.Get("X-Panel-Role")
	want := sign(c[1], c[0], user, role, ts)
	return user != "" && role == "admin" && hmac.Equal([]byte(want), []byte(r.Header.Get("X-Panel-User-Sig")))
}

// --- the core ---

var coreClient = &http.Client{
	Timeout:       5 * time.Second,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func coreCall(module, token, method, p string, body any) ([]byte, int, error) {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, coreURL+p, rd)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("X-Panel-Module", module)
	req.Header.Set("X-Panel-Token", token)
	req.Header.Set("Content-Type", "application/json")
	resp, err := coreClient.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	return out, resp.StatusCode, err
}

func core(method, p string, body any) ([]byte, error) {
	c := creds.Load()
	if c == nil {
		return nil, errors.New("the core has not called yet, so there is no token")
	}
	out, status, err := coreCall(c[0], c[1], method, p, body)
	if err != nil {
		return nil, err
	}
	if status/100 != 2 {
		var result struct {
			Error struct{ Code, Message string }
		}
		if json.Unmarshal(out, &result) == nil && result.Error.Code != "" {
			return nil, fmt.Errorf("core: %d %s: %s", status, result.Error.Code, result.Error.Message)
		}
		return nil, fmt.Errorf("core: HTTP %d", status)
	}
	return out, nil
}

func changed() {
	if _, err := core(http.MethodPost, "/internal/ui/changed", map[string]string{"path": "/"}); err != nil {
		log.Printf("telling the panel: %v", err)
	}
}

// All events refresh the same page. One pending update covers every build,
// even when the previous call to the panel is still in flight.
func (s *server) notify() {
	select {
	case s.changes <- struct{}{}:
	default:
	}
}

// --- building ---

func (s *server) start(name string) (*build, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if b := s.builds[name]; b != nil && b.Status == "running" {
		return nil, errors.New(name + " is already building")
	}
	if s.active >= maxActiveBuilds {
		return nil, errors.New("Builder is busy. Try again when a build finishes.")
	}
	b := &build{Status: "running", notify: s.notify}
	s.builds[name] = b
	s.active++
	return b, nil
}

func (s *server) finish(a App, b *build, tag string, err error) {
	s.mu.Lock()
	b.mu.Lock()
	if err != nil {
		b.Status = "failed"
		b.appendLog(fmt.Appendf(nil, "\nfailed: %v\n", err))
	} else {
		b.Status = "ok"
		b.appendLog(fmt.Appendf(nil, "\ndone: %s runs %s\n", serviceName(a.Name), tag))
	}
	b.mu.Unlock()
	s.active--
	s.mu.Unlock()
	s.notify()
}

func run(ctx context.Context, b *build, dir string, name string, args ...string) error {
	fmt.Fprintf(b, "$ %s %s\n", name, strings.Join(args, " "))
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.WaitDelay = 2 * time.Second
	cmd.Dir = dir
	cmd.Stdout, cmd.Stderr = b, b
	cmd.Env = append(os.Environ(), "GIT_ALLOW_PROTOCOL=https", "GIT_TERMINAL_PROMPT=0")
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return fmt.Errorf("%s: %w", name, ctx.Err())
		}
		return err
	}
	return nil
}

func (s *server) runBuild(a App, b *build) (tag string, err error) {
	// Older apps.json files can contain credentials that would reach git and the build log.
	if !validRepo(a.Repo) {
		return "", errors.New("set a public HTTPS repository URL in apps.json")
	}
	tmp, err := os.MkdirTemp("", "build-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(tmp)

	src := filepath.Join(tmp, "src")
	gitCtx, cancelGit := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancelGit()
	if err := run(gitCtx, b, tmp, "git", "-c", "http.lowSpeedLimit=1", "-c", "http.lowSpeedTime=60",
		"clone", "--depth", "1", "--branch", a.Branch, "--", a.Repo, src); err != nil {
		return "", err
	}
	sha, err := exec.CommandContext(gitCtx, "git", "-C", src, "rev-parse", "--short=12", "HEAD").Output()
	if err != nil {
		return "", err
	}
	cancelGit()
	tag = strings.TrimSpace(string(sha))

	image := pushTo + "/" + a.Name + ":" + tag
	args := []string{"--addr", buildkit}
	if strings.HasPrefix(buildkit, "tcp://") {
		args = append(args,
			"--tlscacert", "/run/secrets/buildkit-ca.pem",
			"--tlscert", "/run/secrets/buildkit-client.pem",
			"--tlskey", "/run/secrets/buildkit-client-key.pem")
	}
	args = append(args, "build", "--progress", "plain",
		"--frontend", "dockerfile.v0",
		"--local", "context=.",
		"--local", "dockerfile="+path.Dir(a.Dockerfile),
		"--opt", "filename="+path.Base(a.Dockerfile),
		"--output", "type=image,name="+image+",push=true")
	buildCtx, cancelBuild := context.WithTimeout(context.Background(), 30*time.Minute)
	defer cancelBuild()
	err = run(buildCtx, b, src, "buildctl", args...)
	if err != nil {
		return "", err
	}
	return tag, s.deploy(a, tag, b)
}

type service struct {
	ID, Name, Image string
	Labels          map[string]string
}

// Only pre-Contract 4 deployments need a name lookup. A saved ID is never replaced.
func existingService(a App) (string, error) {
	id := a.ServiceID
	name := serviceName(a.Name)
	if id == "" {
		body, err := core(http.MethodGet, "/internal/services", nil)
		if err != nil {
			return "", err
		}
		var page struct{ Items []service }
		if err := json.Unmarshal(body, &page); err != nil {
			return "", err
		}
		for _, item := range page.Items {
			if item.Name == name {
				id = item.ID
				break
			}
		}
		if id == "" {
			return "", fmt.Errorf("previously deployed service %s is missing", name)
		}
	}
	body, err := core(http.MethodGet, "/internal/services/"+url.PathEscape(id), nil)
	if err != nil {
		return "", err
	}
	var current service
	if err := json.Unmarshal(body, &current); err != nil {
		return "", err
	}
	image, _, _ := strings.Cut(current.Image, "@")
	if current.ID != id || current.Name != name || current.Labels["panel.owner"] != moduleName || image != pullFrom+"/"+a.Name+":"+a.Tag {
		return "", fmt.Errorf("cannot verify service %s for app %s", id, a.Name)
	}
	return id, nil
}

func (s *server) deploy(a App, tag string, b *build) error {
	name := serviceName(a.Name)
	var body []byte
	var err error
	if a.ServiceID == "" && a.Tag == "" {
		fmt.Fprintf(b, "creating %s\n", name)
		body, err = core(http.MethodPost, "/internal/services", map[string]any{
			"name": name, "image": pullFrom + "/" + a.Name + ":" + tag, "replicas": 1, "labels": a.labels(),
		})
	} else {
		a.ServiceID, err = existingService(a)
		if err != nil {
			return err
		}
		fmt.Fprintf(b, "moving %s to %s\n", name, tag)
		body, err = core(http.MethodPut, "/internal/services/"+url.PathEscape(a.ServiceID)+"/image", map[string]string{"tag": tag})
	}
	if err != nil {
		return err
	}
	var result struct{ ID, Name string }
	if json.Unmarshal(body, &result) != nil || result.ID == "" ||
		(a.ServiceID != "" && result.ID != a.ServiceID) ||
		(a.ServiceID == "" && result.Name != name) {
		return errors.New("core returned an unexpected service identity")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	i := slices.IndexFunc(s.apps, func(x App) bool { return x.Name == a.Name })
	if i < 0 {
		return errors.New("app disappeared during deployment")
	}
	s.apps[i].ServiceID, s.apps[i].Tag = result.ID, tag
	if err := s.save(); err != nil {
		return fmt.Errorf("deployed %s but could not save service ID and tag: %w", result.ID, err)
	}
	return nil
}

// --- pages and actions ---

type block = map[string]any

func (s *server) page(selected string) []block {
	s.mu.Lock()
	apps := slices.Clone(s.apps)
	s.mu.Unlock()

	rows := make([]block, 0, len(apps))
	for _, a := range apps {
		rows = append(rows, block{
			"name":   block{"text": a.Name, "href": block{"path": "/?app=" + url.QueryEscape(a.Name)}},
			"repo":   a.repoLabel(),
			"tag":    or(a.Tag, "–"),
			"status": s.status(a.Name),
		})
	}
	blocks := []block{
		{"type": "heading", "level": 1, "text": "Builder"},
		{"type": "table", "empty": "No apps yet.", "rows": rows, "columns": []block{
			{"key": "name", "title": "App"}, {"key": "repo", "title": "Repository"},
			{"key": "tag", "title": "Running"}, {"key": "status", "title": "Last build", "type": "chip"},
		}},
	}
	if a, ok := s.app(selected); ok {
		blocks = append(blocks, s.detail(a)...)
	}
	return append(blocks,
		block{"type": "heading", "text": "Add an app"},
		block{"type": "form", "action": "/action/create-app", "submit": "Add", "fields": []block{
			{"name": "name", "label": "Name"},
			{"name": "repo", "label": "Repository (https://…)"},
			{"name": "branch", "label": "Branch", "value": "main"},
			{"name": "dockerfile", "label": "Dockerfile", "value": "Dockerfile"},
			{"name": "port", "label": "Container port", "type": "number", "value": 8080},
			{"name": "domain", "label": "Domain (empty: no Traefik)"},
		}},
	)
}

func (s *server) status(name string) block {
	s.mu.Lock()
	b := s.builds[name]
	s.mu.Unlock()
	if b == nil {
		return block{"text": "–"}
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	switch b.Status {
	case "ok":
		return block{"text": "ok", "tone": "ok"}
	case "failed":
		return block{"text": "failed", "tone": "bad"}
	}
	return block{"text": "building"}
}

func (s *server) detail(a App) []block {
	s.mu.Lock()
	b := s.builds[a.Name]
	s.mu.Unlock()
	logText := "No build since this module started."
	if b != nil {
		logText = b.text()
	}
	return []block{
		{"type": "heading", "text": a.Name},
		{"type": "facts", "items": []block{
			{"label": "Repository", "value": a.repoLabel()}, {"label": "Branch", "value": a.Branch},
			{"label": "Dockerfile", "value": a.Dockerfile}, {"label": "Port", "value": strconv.Itoa(a.Port)},
			{"label": "Domain", "value": or(a.Domain, "none")}, {"label": "Service", "value": serviceName(a.Name)},
		}},
		{"type": "button", "label": "Build and deploy", "action": "/action/build", "values": map[string]string{"name": a.Name},
			"confirm": "Build " + a.Name + " from " + a.Branch + " and deploy it?"},
		{"type": "code", "title": "Last build", "text": logText},
	}
}

func serveManifest(w http.ResponseWriter, r *http.Request) {
	learn(r)
	w.Header().Set("Content-Type", "application/json")
	io.WriteString(w, manifest)
}

func main() {
	s := &server{changes: make(chan struct{}, 1)}
	if err := os.MkdirAll(dataDir, 0o700); err != nil {
		log.Fatal(err)
	}
	if err := s.load(); err != nil {
		log.Fatal(err)
	}
	go func() {
		for range s.changes {
			changed()
		}
	}()
	http.HandleFunc("GET /manifest", serveManifest)
	http.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "ok") })

	http.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		if !admin(r, time.Now()) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"ui": 2, "blocks": s.page(r.URL.Query().Get("app"))})
	})

	http.HandleFunc("POST /action/create-app", s.action(func(v map[string]string) (string, error) {
		a, err := newApp(v)
		if err != nil {
			return "", err
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		if slices.ContainsFunc(s.apps, func(x App) bool { return x.Name == a.Name }) {
			return "", errors.New("name: there is an app " + a.Name + " already")
		}
		s.apps = append(s.apps, a)
		if err := s.save(); err != nil {
			s.apps = s.apps[:len(s.apps)-1]
			return "", err
		}
		return "added " + a.Name, nil
	}))
	http.HandleFunc("POST /action/build", s.action(func(v map[string]string) (string, error) {
		a, ok := s.app(v["name"])
		if !ok {
			return "", errors.New("no such app")
		}
		b, err := s.start(a.Name)
		if err != nil {
			return "", err
		}
		go func() {
			tag, err := s.runBuild(a, b)
			s.finish(a, b, tag, err)
		}()
		return "building " + a.Name, nil
	}))

	addr := env("ADDR", ":8080")
	log.Printf("builder-module on %s", addr)
	httpServer := &http.Server{
		Addr:              addr,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       time.Minute,
		MaxHeaderBytes:    32 << 10,
	}
	log.Fatal(httpServer.ListenAndServe())
}

func actionError(w http.ResponseWriter, message string) {
	fields := map[string]string{}
	if key, detail, ok := strings.Cut(message, ": "); ok {
		fields[key] = detail
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusUnprocessableEntity)
	json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"message": message, "fields": fields}})
}

func (s *server) action(f func(map[string]string) (string, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !admin(r, time.Now()) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
		dec.UseNumber()
		var input map[string]any
		if dec.Decode(&input) != nil || input == nil || dec.Decode(new(any)) != io.EOF {
			actionError(w, "Expected a JSON object")
			return
		}
		v := map[string]string{}
		for key, value := range input {
			if key == "port" {
				n, ok := value.(json.Number)
				if !ok {
					actionError(w, "port: expected a number")
					return
				}
				v[key] = n.String()
			} else {
				str, ok := value.(string)
				if !ok {
					actionError(w, "Expected a string field")
					return
				}
				v[key] = str
			}
		}
		msg, err := f(v)
		if err != nil {
			actionError(w, err.Error())
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"message": msg, "refresh": true})
	}
}
