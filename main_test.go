package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestBuildAdmissionLimitsConcurrentApps(t *testing.T) {
	s := &server{builds: make(map[string]*build)}
	var started atomic.Int32
	var wg sync.WaitGroup
	for i := range 10 {
		wg.Go(func() {
			if _, err := s.start(strconv.Itoa(i)); err == nil {
				started.Add(1)
			}
		})
	}
	wg.Wait()
	if got := started.Load(); got != maxActiveBuilds {
		t.Fatalf("started %d builds, want %d", got, maxActiveBuilds)
	}
	for name, b := range s.builds {
		if _, err := s.start(name); err == nil {
			t.Fatal("accepted a second build for the same app")
		}
		s.finish(App{Name: name}, b, "", errors.New("build failed"))
		break
	}
	if _, err := s.start("another"); err != nil {
		t.Fatalf("capacity did not return after failure: %v", err)
	}
}

func TestRunRespectsCancellation(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	b := &build{notify: func() {}}
	if err := run(ctx, b, t.TempDir(), executable); !errors.Is(err, context.Canceled) {
		t.Fatalf("run returned %v, want context.Canceled", err)
	}
}

func TestNewAppKeepsToASmallAlphabet(t *testing.T) {
	ok := map[string]string{"name": "shop", "repo": "https://github.com/x/shop"}
	a, err := newApp(ok)
	if err != nil || a.Branch != "main" || a.Dockerfile != "Dockerfile" || a.Port != 8080 {
		t.Fatalf("defaults: %+v %v", a, err)
	}

	for name, c := range map[string]struct{ key, value, want string }{
		"an upper-case name":       {"name", "Shop", "name:"},
		"a name with a slash":      {"name", "a/b", "name:"},
		"a git option as a repo":   {"repo", "--upload-pack=x", "repo:"},
		"a local repo":             {"repo", "file:///etc", "repo:"},
		"a ssh repo":               {"repo", "ssh://host/x", "repo:"},
		"a repo with a space":      {"repo", "https://h/x y", "repo:"},
		"a repo without a host":    {"repo", "https:///project.git", "repo:"},
		"a repo with credentials":  {"repo", "https://alice:secret@example.test/shop", "repo:"},
		"a token as a username":    {"repo", "https://secret@example.test/shop", "repo:"},
		"a repo with a query":      {"repo", "https://example.test/shop?token=secret", "repo:"},
		"a repo with a fragment":   {"repo", "https://example.test/shop#secret", "repo:"},
		"a branch that is a flag":  {"branch", "-x", "branch:"},
		"a dockerfile that climbs": {"dockerfile", "a/../../x", "dockerfile:"},
		"an absolute dockerfile":   {"dockerfile", "/etc/passwd", "dockerfile:"},
		"port 0":                   {"port", "0", "port:"},
		"port 70000":               {"port", "70000", "port:"},
		"a domain with a backtick": {"domain", "a`) || Host(`b", "domain:"},
	} {
		v := map[string]string{}
		for k, x := range ok {
			v[k] = x
		}
		v[c.key] = c.value
		if _, err := newApp(v); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v, want %q", name, err, c.want)
		}
	}
}

func TestSavedRepositoryCredentialsStayOutOfPagesAndLogs(t *testing.T) {
	a := App{Name: "shop", Repo: "https://secret@example.test/shop"}
	s := &server{apps: []App{a}}
	doc, err := json.Marshal(s.page(a.Name))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(doc, []byte("secret")) {
		t.Fatal("saved credentials appeared on the app page")
	}
	t.Setenv("PATH", t.TempDir())
	b := &build{notify: func() {}}
	if _, err := s.runBuild(a, b); err == nil || strings.Contains(err.Error(), "secret") || b.text() != "" {
		t.Fatal("expected to reject the saved repository before logging or running git")
	}
}

func TestLabelsRouteOnlyWithADomain(t *testing.T) {
	a := App{Name: "shop", Port: 3000}
	if len(a.labels()) != 0 {
		t.Error("no domain, but labels")
	}
	a.Domain = "shop.example.com"
	l := a.labels()
	if l["traefik.http.routers.app_shop.rule"] != "Host(`shop.example.com`)" ||
		l["traefik.http.services.app_shop.loadbalancer.server.port"] != "3000" ||
		l["traefik.http.routers.app_shop.tls.certresolver"] != resolver {
		t.Errorf("%v", l)
	}
}

func TestOnlyTheCoreCanSayWhoIsAdmin(t *testing.T) {
	previous := creds.Swap(&[2]string{moduleName, "tok"})
	t.Cleanup(func() { creds.Store(previous) })
	now := time.Now()
	req := func(role string, at time.Time, sig string) *http.Request {
		r := httptest.NewRequest("GET", "/", nil)
		r.Header.Set("X-Panel-Module", moduleName)
		r.Header.Set("X-Panel-Token", "tok")
		ts := at.Unix()
		r.Header.Set("X-Panel-User", "ann")
		r.Header.Set("X-Panel-Role", role)
		r.Header.Set("X-Panel-Time", strconv.FormatInt(ts, 10))
		if sig == "" {
			sig = sign("tok", moduleName, "ann", role, ts)
		}
		r.Header.Set("X-Panel-User-Sig", sig)
		return r
	}
	wrongModule := req("admin", now, "")
	wrongModule.Header.Set("X-Panel-Module", moduleName+"-other")
	noToken := req("admin", now, "")
	noToken.Header.Del("X-Panel-Token")
	wrongToken := req("admin", now, "")
	wrongToken.Header.Set("X-Panel-Token", "stale")
	noUser := req("admin", now, sign("tok", moduleName, "", "admin", now.Unix()))
	noUser.Header.Del("X-Panel-User")
	for name, c := range map[string]struct {
		r    *http.Request
		want bool
	}{
		"an admin signed by the core": {req("admin", now, ""), true},
		"an operator":                 {req("operator", now, ""), false},
		"a forged signature":          {req("admin", now, strings.Repeat("0", 64)), false},
		"a replay from an hour ago":   {req("admin", now.Add(-time.Hour), ""), false},
		"a signature of another role": {req("admin", now, sign("tok", moduleName, "ann", "viewer", now.Unix())), false},
		"a different module header":   {wrongModule, false},
		"a missing module credential": {noToken, false},
		"a stale module credential":   {wrongToken, false},
		"a missing user":              {noUser, false},
	} {
		if got := admin(c.r, now); got != c.want {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
}

func TestLearnIgnoresAnotherModule(t *testing.T) {
	var calls atomic.Int32
	panel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer panel.Close()
	previousURL := coreURL
	coreURL = panel.URL
	t.Cleanup(func() { coreURL = previousURL })
	known := &[2]string{moduleName, "current"}
	previous := creds.Swap(known)
	t.Cleanup(func() { creds.Store(previous) })
	other := httptest.NewRequest("GET", "/manifest", nil)
	other.Header.Set("X-Panel-Module", moduleName+"-other")
	other.Header.Set("X-Panel-Token", "unrelated")
	learn(other)
	if creds.Load() != known || calls.Load() != 0 {
		t.Fatal("unexpected credential verification or change")
	}
}

func TestBuildLogKeepsTheTail(t *testing.T) {
	b := &build{notify: func() {}}
	for range 10 {
		b.Write([]byte(strings.Repeat("x", maxLog/2)))
	}
	b.Write([]byte("END"))
	if got := b.text(); len(got) > maxLog || !strings.HasSuffix(got, "END") {
		t.Errorf("%d bytes, ends %q", len(got), got[len(got)-3:])
	}
}

func TestBuildLogBoundsEveryWrite(t *testing.T) {
	b := &build{notify: func() {}}
	big := bytes.Repeat([]byte("abcd"), maxLog)
	if n, err := b.Write(big); n != len(big) || err != nil {
		t.Fatalf("write: n=%d err=%v", n, err)
	}
	if b.log.Cap() >= len(big) {
		t.Fatal("the build retains an oversized buffer")
	}
	b.Write([]byte("END"))
	if b.log.Len() != maxLog || b.text() != string(big[len(big)-maxLog+3:])+"END" {
		t.Fatal("unexpected log tail after a small write")
	}
	s := &server{active: 1}
	s.finish(App{Name: "shop"}, b, "", errors.New("oops"))
	if b.log.Len() != maxLog || !strings.HasSuffix(b.text(), "failed: oops\n") {
		t.Fatal("unexpected log tail after the build finished")
	}
}

func TestBuildCoalescesLogNotifications(t *testing.T) {
	notifications := 0
	b := &build{notify: func() { notifications++ }}
	b.Write([]byte("first"))
	b.Write([]byte("second"))
	if notifications != 1 || b.text() != "firstsecond" {
		t.Fatalf("notifications=%d, log=%q", notifications, b.text())
	}
	b.last = time.Now().Add(-logRefreshInterval)
	b.Write([]byte("third"))
	if notifications != 2 {
		t.Fatalf("notifications after the interval=%d", notifications)
	}
}

func TestSlowPanelKeepsOnlyOnePendingUpdate(t *testing.T) {
	s := &server{builds: make(map[string]*build), changes: make(chan struct{}, 1)}
	b, err := s.start("shop")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		b.Write([]byte("first"))
		b.last = time.Now().Add(-logRefreshInterval)
		b.Write([]byte("second"))
		s.finish(App{Name: "shop"}, b, "", errors.New("oops"))
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("build blocked on a pending panel update")
	}
	if len(s.changes) != 1 || !strings.Contains(b.text(), "firstsecond") {
		t.Fatal("missed an update or a log write")
	}
}

func TestDeployIdentity(t *testing.T) {
	const host = "registry.test:5443"
	for _, tc := range []struct {
		name, id, tag, owner, image, returnedID string
		status                                  int
		calls                                   string
	}{
		{"create", "", "", "", "", "created", 201, "create"},
		{"restart", "original", "old", "builder", host + "/shop:old", "original", 200, "get put"},
		{"legacy", "", "old", "builder", host + "/shop:old@sha256:abc", "original", 200, "list get put"},
		{"foreign", "", "old", "other", host + "/shop:old", "original", 0, "list get"},
		{"different repository", "", "old", "builder", host + "/other:old", "original", 0, "list get"},
		{"missing legacy", "", "old", "", "", "", 0, "list"},
		{"missing", "original", "old", "", "", "", 404, "get"},
		{"replaced", "original", "old", "builder", host + "/shop:old", "replacement", 0, "get"},
		{"denied", "", "old", "builder", host + "/shop:old", "original", 403, "list get put"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			oldURL, oldDir, oldPull, oldName := coreURL, dataDir, pullFrom, moduleName
			oldCreds := creds.Swap(&[2]string{"builder", "token"})
			defer func() {
				coreURL, dataDir, pullFrom, moduleName = oldURL, oldDir, oldPull, oldName
				creds.Store(oldCreds)
			}()
			dataDir, pullFrom, moduleName = t.TempDir(), host, "builder"
			a := App{Name: "shop", ServiceID: tc.id, Tag: tc.tag, Repo: "https://example.test/shop", Port: 9000, Branch: "main", Dockerfile: "Dockerfile", Domain: "shop.test"}
			s := &server{apps: []App{a}}
			if err := s.save(); err != nil {
				t.Fatal(err)
			}
			var calls []string
			panel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.Path {
				case "GET /internal/services":
					calls = append(calls, "list")
					items := []service{}
					if tc.returnedID != "" {
						items = append(items, service{ID: "original", Name: "app_shop"})
					}
					json.NewEncoder(w).Encode(map[string]any{"items": items})
				case "GET /internal/services/original":
					calls = append(calls, "get")
					if tc.status == 404 {
						w.WriteHeader(404)
						return
					}
					json.NewEncoder(w).Encode(service{ID: tc.returnedID, Name: "app_shop", Image: tc.image, Labels: map[string]string{"panel.owner": tc.owner}})
				case "POST /internal/services":
					calls = append(calls, "create")
					var body struct{ Name, Image string }
					if json.NewDecoder(r.Body).Decode(&body) != nil || body.Name != "app_shop" || body.Image != host+"/shop:new" {
						t.Error(body)
					}
					w.WriteHeader(201)
					json.NewEncoder(w).Encode(map[string]string{"name": "app_shop", "id": "created"})
				case "PUT /internal/services/original/image":
					calls = append(calls, "put")
					var body struct{ Tag string }
					if json.NewDecoder(r.Body).Decode(&body) != nil || body.Tag != "new" {
						t.Error(body)
					}
					if tc.status == 403 {
						w.WriteHeader(403)
						w.Write([]byte(`{"error":{"code":"permission_denied","message":"Missing permission"}}`))
						return
					}
					json.NewEncoder(w).Encode(map[string]string{"id": "original", "service": "app_shop"})
				default:
					t.Errorf("unexpected %s %s", r.Method, r.URL)
					w.WriteHeader(500)
				}
			}))
			coreURL = panel.URL
			err := s.deploy(a, "new", &build{notify: func() {}})
			panel.Close()
			if got := strings.Join(calls, " "); got != tc.calls {
				t.Fatalf("calls %q, want %q", got, tc.calls)
			}
			if tc.status/100 == 2 {
				if err != nil {
					t.Fatal(err)
				}
				a.ServiceID, a.Tag = tc.returnedID, "new"
			} else if err == nil || tc.status == 403 && !strings.Contains(err.Error(), "permission_denied: Missing permission") {
				t.Fatalf("unexpected error %v", err)
			}
			restarted := &server{}
			if err := restarted.load(); err != nil {
				t.Fatal(err)
			}
			if got, ok := restarted.app("shop"); !ok || got != a {
				t.Fatalf("saved %+v, want %+v", got, a)
			}
		})
	}
}

func TestUI2Action(t *testing.T) {
	previous := creds.Swap(&[2]string{moduleName, "tok"})
	defer creds.Store(previous)
	s := &server{}
	handler := s.action(func(v map[string]string) (string, error) {
		_, err := newApp(v)
		return "added", err
	})
	for _, test := range []struct {
		port   string
		status int
		want   string
	}{
		{"8080", 200, `"refresh":true`},
		{"0", 422, `"fields":{"port":`},
		{`"8080"`, 422, `"fields":{"port":`},
	} {
		r := httptest.NewRequest("POST", "/action/create-app", strings.NewReader(`{"name":"shop","repo":"https://example.test/shop","port":`+test.port+`}`))
		ts := time.Now().Unix()
		r.Header.Set("X-Panel-Module", moduleName)
		r.Header.Set("X-Panel-Token", "tok")
		r.Header.Set("X-Panel-User", "ann")
		r.Header.Set("X-Panel-Role", "admin")
		r.Header.Set("X-Panel-Time", strconv.FormatInt(ts, 10))
		r.Header.Set("X-Panel-User-Sig", sign("tok", moduleName, "ann", "admin", ts))
		w := httptest.NewRecorder()
		handler(w, r)
		if w.Code != test.status || !strings.Contains(w.Body.String(), test.want) {
			t.Fatalf("port %s: %d %s", test.port, w.Code, w.Body.String())
		}
	}
}
