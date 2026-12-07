package main

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/9elt/bumboat/api"
	tea "github.com/charmbracelet/bubbletea"
)

func testDaemon(t *testing.T) *daemon {
	t.Helper()
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "logs"), 0o700)
	st, err := openStore(dir, filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatal(err)
	}
	d := &daemon{
		dir: dir, st: st,
		live: map[string]*live{}, pending: map[string]*api.Deployment{}, running: map[string]bool{}, cancels: map[string]context.CancelCauseFunc{},
		stats: map[string][2]float64{}, wake: make(chan struct{}, 1), subs: map[chan *api.ServiceList]bool{},
	}
	d.gh = &github{st: st, tokens: map[string]ghToken{}}
	d.px = newProxy(d)
	return d
}

func TestStoreValidationAndSecrets(t *testing.T) {
	d := testDaemon(t)
	for _, bad := range []*api.Service{
		{Name: "Bad Name", Source: "image", Image: "nginx"},
		{Name: "web", Source: "github", Repo: "nope", Branch: "main"},
		{Name: "web", Source: "image", Image: "nginx", Domains: []*api.Domain{{Host: "example.com"}}},
		{Name: "web", Source: "image", Image: "nginx", Port: 80, Domains: []*api.Domain{{Host: "example.com", Path: "/api/"}}},
		{Name: "web", Source: "image", Image: "nginx", Env: []*api.EnvVar{{Key: "1BAD"}}},
		{Name: "web", Source: "github", Repo: "a/b", Branch: "main", Dockerfile: "../etc/passwd"},
	} {
		if err := d.st.saveService(bad, true, false); err == nil {
			t.Errorf("saved invalid service %+v", bad)
		}
	}

	sv := &api.Service{Name: "web", Source: "image", Image: "nginx", Port: 80,
		Env:     []*api.EnvVar{{Key: "SECRET", Value: "hunter2", Build: true}},
		Domains: []*api.Domain{{Host: "example.com"}, {Host: "example.com", Path: "/api"}},
		Volumes: []*api.Volume{{Name: "data", Path: "/data"}},
	}
	if err := d.st.saveService(sv, true, false); err != nil {
		t.Fatal(err)
	}
	var raw string
	d.st.db.QueryRow(`SELECT value FROM env`).Scan(&raw)
	if strings.Contains(raw, "hunter2") {
		t.Fatal("env value stored in plain text")
	}
	got, err := d.st.service("web")
	if err != nil || got.Env[0].Value != "hunter2" || !got.Env[0].Build || len(got.Domains) != 2 || got.Volumes[0].Path != "/data" {
		t.Fatalf("round trip: %+v %v", got, err)
	}
	if err := d.st.saveService(&api.Service{Name: "other", Source: "image", Image: "x", Port: 1, Domains: []*api.Domain{{Host: "example.com"}}}, true, false); err == nil {
		t.Fatal("two services claimed the same domain")
	}

	dep := &api.Deployment{Service: "web", Status: "live", Started: 1}
	d.st.addDeployment(dep)
	d.st.setLive("web", dep.Id)
	got.Port = 81
	if err := d.st.saveService(got, false, true); err != nil {
		t.Fatal(err)
	}
	if got, _ = d.st.service("web"); !got.Dirty {
		t.Fatal("changing the port of a live service should mark it dirty")
	}
	d.st.setSetting("secret_github_key", "pem")
	if d.st.setting("secret_github_key") != "pem" {
		t.Fatal("secret setting round trip")
	}
}

func TestUpdateServiceDirtyOnlyForDeployChanges(t *testing.T) {
	d := testDaemon(t)
	ctx := context.Background()
	sv := &api.Service{Name: "web", Source: "image", Image: "nginx", Port: 80, AutoDeploy: true}
	if _, err := d.CreateService(ctx, sv); err != nil {
		t.Fatal(err)
	}
	dep := &api.Deployment{Service: "web", Status: "live", Started: 1}
	d.st.addDeployment(dep)
	d.st.setLive("web", dep.Id)

	sv.Domains = []*api.Domain{{Host: "web.localhost"}}
	if got, err := d.UpdateService(ctx, sv); err != nil || got.Dirty {
		t.Fatalf("adding a domain needs no redeploy: dirty=%v err=%v", got.GetDirty(), err)
	}
	sv.Env = []*api.EnvVar{{Key: "A", Value: "1"}}
	if got, err := d.UpdateService(ctx, sv); err != nil || !got.Dirty {
		t.Fatalf("an env change needs a redeploy: dirty=%v err=%v", got.GetDirty(), err)
	}
}

func TestQueueSupersedesPendingDeployments(t *testing.T) {
	d := testDaemon(t)
	d.st.saveService(&api.Service{Name: "web", Source: "image", Image: "nginx"}, true, false)
	first, err := d.enqueue("web", &api.Deployment{Sha: "a"})
	if err != nil {
		t.Fatal(err)
	}
	second, _ := d.enqueue("web", &api.Deployment{Sha: "b"})
	if got, _ := d.st.deployment(first.Id); got.Status != "superseded" {
		t.Fatalf("first deployment is %s", got.Status)
	}
	if d.pending["web"].Id != second.Id {
		t.Fatal("the newest push should be the pending one")
	}
	if _, err := d.enqueue("nope", &api.Deployment{}); err == nil {
		t.Fatal("enqueued a deployment for a missing service")
	}
}

func TestWebhookPush(t *testing.T) {
	d := testDaemon(t)
	d.st.addGitHubApp(ghApp{id: 1, slug: "personal", key: "k", webhook: "other"})
	d.st.addGitHubApp(ghApp{id: 2, slug: "org", key: "k", webhook: "s3cret"})
	d.st.setSetting("webhook_host", "hooks.localhost")
	d.st.saveService(&api.Service{Name: "api", Source: "github", Repo: "acme/api", Branch: "main", AutoDeploy: true}, true, false)
	d.st.saveService(&api.Service{Name: "manual", Source: "github", Repo: "acme/api", Branch: "main"}, true, false)
	d.st.saveService(&api.Service{Name: "staging", Source: "github", Repo: "acme/api", Branch: "dev", AutoDeploy: true}, true, false)

	body := `{"ref":"refs/heads/main","after":"abc123","repository":{"full_name":"Acme/API"},"head_commit":{"message":"fix: things\n\nmore"}}`
	target := ""
	send := func(sig string) int {
		req := httptest.NewRequest("POST", "https://hooks.localhost/webhooks/github", strings.NewReader(body))
		req.Header.Set("X-GitHub-Event", "push")
		req.Header.Set("X-Hub-Signature-256", sig)
		req.Header.Set("X-GitHub-Hook-Installation-Target-ID", target)
		rec := httptest.NewRecorder()
		d.px.serve(rec, req)
		return rec.Code
	}
	if code := send("sha256=deadbeef"); code != http.StatusUnauthorized {
		t.Fatalf("bad signature got %d", code)
	}
	mac := "sha256=" + hmacHex("s3cret", body)
	if target = "1"; send(mac) != http.StatusUnauthorized {
		t.Fatal("a delivery signed with the org app's secret passed as the personal app's")
	}
	if target = "2"; send(mac) != http.StatusAccepted {
		t.Fatal("good signature from the second app was rejected")
	}
	if len(d.pending) != 1 || d.pending["api"] == nil || d.pending["api"].Sha != "abc123" || d.pending["api"].Message != "fix: things" {
		t.Fatalf("pending: %+v", d.pending)
	}
}

func hmacHex(secret, body string) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(body))
	return hex.EncodeToString(mac.Sum(nil))
}

func TestGitHubManifestFlowAndTokens(t *testing.T) {
	d := testDaemon(t)
	key, _ := rsa.GenerateKey(rand.Reader, 2048)
	keyPEM := string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)}))

	var statuses []string
	gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/app-manifests/CODE/conversions":
			json.NewEncoder(w).Encode(map[string]any{"id": 42, "slug": "bumboat-test", "pem": keyPEM, "webhook_secret": "whsec", "html_url": "https://github.com/apps/bumboat-test", "owner": map[string]string{"login": "acme"}})
		case r.URL.Path == "/repos/acme/api/installation" && strings.Contains(jwtClaims(r), `"iss":"41"`):
			http.NotFound(w, r) // the other app is not installed on acme/api
		case r.URL.Path == "/repos/acme/api/installation":
			jwt := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			parts := strings.Split(jwt, ".")
			sig, _ := base64.RawURLEncoding.DecodeString(parts[2])
			sum := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
			if rsa.VerifyPKCS1v15(&key.PublicKey, crypto.SHA256, sum[:], sig) != nil {
				http.Error(w, "bad jwt", 401)
				return
			}
			claims, _ := base64.RawURLEncoding.DecodeString(parts[1])
			if !strings.Contains(string(claims), `"iss":"42"`) {
				http.Error(w, "bad iss", 401)
				return
			}
			w.Write([]byte(`{"id":7}`))
		case r.URL.Path == "/app/installations/7/access_tokens":
			w.Write([]byte(`{"token":"ghs_x","expires_at":"` + time.Now().Add(time.Hour).Format(time.RFC3339) + `"}`))
		case r.URL.Path == "/repos/acme/api/branches":
			if r.Header.Get("Authorization") != "Bearer ghs_x" {
				http.Error(w, "no token", 401)
				return
			}
			w.Write([]byte(`[{"name":"main"},{"name":"dev"}]`))
		case r.URL.Path == "/repos/acme/api/contents/Dockerfile":
			http.NotFound(w, r)
		case strings.HasPrefix(r.URL.Path, "/repos/acme/api/statuses/"):
			body, _ := io.ReadAll(r.Body)
			statuses = append(statuses, string(body))
		case r.URL.Path == "/repos/acme/api/deployments":
			w.Write([]byte(`{"id":99}`))
		case r.URL.Path == "/repos/acme/api/deployments/99/statuses":
			body, _ := io.ReadAll(r.Body)
			statuses = append(statuses, string(body))
		default:
			http.NotFound(w, r)
		}
	}))
	defer gh.Close()
	githubAPI = gh.URL

	reply, err := d.ConnectGitHub(context.Background(), &api.ConnectGitHubRequest{WebhookHost: "hooks.localhost"})
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(reply.Url)
	token := u.Query().Get("token")

	rec := httptest.NewRecorder()
	d.px.serve(rec, httptest.NewRequest("GET", "https://hooks.localhost/setup/github?token="+token, nil))
	if !strings.Contains(rec.Body.String(), "https://github.com/settings/apps/new?state="+token) || !strings.Contains(rec.Body.String(), "webhooks/github") {
		t.Fatalf("manifest page: %s", rec.Body)
	}
	rec = httptest.NewRecorder()
	d.px.serve(rec, httptest.NewRequest("GET", "https://hooks.localhost/setup/github/callback?code=CODE&state=wrong", nil))
	if rec.Code != http.StatusForbidden {
		t.Fatalf("callback with a wrong state got %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	d.px.serve(rec, httptest.NewRequest("GET", "https://hooks.localhost/setup/github/callback?code=CODE&state="+token, nil))
	if rec.Code != http.StatusFound || rec.Header().Get("Location") != "https://github.com/apps/bumboat-test/installations/new" {
		t.Fatalf("callback: %d %s", rec.Code, rec.Header().Get("Location"))
	}
	// an app connected earlier for another account, which acme/api is not part of
	other, _ := rsa.GenerateKey(rand.Reader, 2048)
	d.st.addGitHubApp(ghApp{41, "bumboat-personal", "9elt", string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(other)})), "x"})
	apps, err := d.st.githubApps()
	if err != nil || len(apps) != 2 || apps[0].id != 41 || apps[1].slug != "bumboat-test" || apps[1].owner != "acme" || apps[1].webhook != "whsec" || d.checkSetupToken(token) {
		t.Fatalf("app credentials not stored or setup token still valid: %+v %v", apps, err)
	}

	branches, err := d.ListBranches(context.Background(), &api.Ref{Name: "acme/api"})
	if err != nil || strings.Join(branches.Branches, ",") != "main,dev" {
		t.Fatalf("branches: %v %v", branches, err)
	}
	if s, err := d.SuggestBuild(context.Background(), &api.SuggestBuildRequest{Repo: "acme/api", Branch: "main"}); err != nil || s.Build != "railpack" {
		t.Fatalf("suggest: %v %v", s, err)
	}
	var ghDeployment int64
	d.gh.report(context.Background(), "acme/api", "abc", "api", "success", "ok", "https://api.example.com", &ghDeployment)
	if ghDeployment != 99 || len(statuses) != 2 || !strings.Contains(statuses[0], `"state":"success"`) || !strings.Contains(statuses[1], "api.example.com") {
		t.Fatalf("report: %d %v", ghDeployment, statuses)
	}

	if _, err := d.DisconnectGitHub(context.Background(), &api.Ref{Name: "bumboat-test"}); err != nil {
		t.Fatal(err)
	}
	if _, err := d.ListBranches(context.Background(), &api.Ref{Name: "acme/api"}); err == nil || !strings.Contains(err.Error(), "no connected GitHub app") {
		t.Fatalf("branches after disconnecting the repo's app: %v", err)
	}
}

func jwtClaims(r *http.Request) string {
	parts := strings.Split(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "), ".")
	if len(parts) != 3 {
		return ""
	}
	claims, _ := base64.RawURLEncoding.DecodeString(parts[1])
	return string(claims)
}

func TestSingleGitHubAppMoves(t *testing.T) {
	dir := t.TempDir()
	st, err := openStore(dir, filepath.Join(dir, "master.key"))
	if err != nil {
		t.Fatal(err)
	}
	st.setSetting("github_app_id", "42")
	st.setSetting("github_app", "bumboat-old")
	st.setSetting("secret_github_key", "pem")
	st.setSetting("secret_github_webhook", "whsec")
	st.db.Close()
	if st, err = openStore(dir, filepath.Join(dir, "master.key")); err != nil {
		t.Fatal(err)
	}
	apps, err := st.githubApps()
	if err != nil || len(apps) != 1 || apps[0].id != 42 || apps[0].slug != "bumboat-old" || apps[0].key != "pem" || apps[0].webhook != "whsec" {
		t.Fatalf("apps: %+v %v", apps, err)
	}
	if st.setting("github_app_id") != "" || st.setting("secret_github_key") != "" {
		t.Fatal("the old settings were kept")
	}
}

func TestProxyRouting(t *testing.T) {
	d := testDaemon(t)
	backend := func(name string) (string, int32) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Write([]byte(name + " " + r.Host + " " + r.Header.Get("X-Forwarded-Proto")))
		}))
		t.Cleanup(srv.Close)
		host, port, _ := net.SplitHostPort(strings.TrimPrefix(srv.URL, "http://"))
		p, _ := strconv.Atoi(port)
		return host, int32(p)
	}
	webIP, webPort := backend("web")
	apiIP, apiPort := backend("api")
	d.st.saveService(&api.Service{Name: "web", Source: "image", Image: "x", Port: webPort, Domains: []*api.Domain{{Host: "app.localhost"}}}, true, false)
	d.st.saveService(&api.Service{Name: "api", Source: "image", Image: "x", Port: apiPort, Domains: []*api.Domain{{Host: "app.localhost", Path: "/api"}}}, true, false)
	d.st.saveService(&api.Service{Name: "down", Source: "image", Image: "x", Port: 1, Domains: []*api.Domain{{Host: "down.localhost"}}}, true, false)
	d.live["web"] = &live{"c1", webIP, webPort, 1}
	d.live["api"] = &live{"c2", apiIP, apiPort, 2}
	d.routes()

	get := func(target string) (int, string) {
		rec := httptest.NewRecorder()
		d.px.serveHTTP(rec, httptest.NewRequest("GET", target, nil))
		return rec.Code, rec.Body.String()
	}
	for target, want := range map[string]string{
		"http://app.localhost/":        "web app.localhost",
		"http://app.localhost/apiary":  "web",
		"http://app.localhost/api":     "api app.localhost",
		"http://app.localhost/api/v1/": "api",
	} {
		if code, body := get(target); code != 200 || !strings.HasPrefix(body, want) {
			t.Errorf("%s: %d %q, want %q", target, code, body, want)
		}
	}
	if code, _ := get("http://down.localhost/"); code != http.StatusServiceUnavailable {
		t.Errorf("not running service: %d", code)
	}
	if code, _ := get("http://unknown.localhost/"); code != http.StatusNotFound {
		t.Errorf("unknown host: %d", code)
	}
	rec := httptest.NewRecorder()
	d.px.serveHTTP(rec, httptest.NewRequest("GET", "http://example.com/path?q=1", nil))
	if rec.Code != http.StatusPermanentRedirect || rec.Header().Get("Location") != "https://example.com/path?q=1" {
		t.Errorf("public host over http: %d %s", rec.Code, rec.Header().Get("Location"))
	}

	// redirects keep the path and query and go straight to the first domain
	if err := d.st.saveService(&api.Service{Name: "site", Source: "image", Image: "x", Port: 1,
		Domains: []*api.Domain{{Host: "example.com"}}, Redirects: []*api.Domain{{Host: "www.example.com"}, {Host: "old.localhost"}}}, true, false); err != nil {
		t.Fatal(err)
	}
	d.st.saveService(&api.Service{Name: "docs", Source: "image", Image: "x", Port: 1,
		Domains: []*api.Domain{{Host: "docs.localhost", Path: "/v2"}}, Redirects: []*api.Domain{{Host: "old-docs.localhost"}}}, true, false)
	d.px.managed["example.com"], d.px.managed["www.example.com"] = true, true // no real certificates in tests
	d.routes()
	for target, want := range map[string]string{
		"http://www.example.com/pricing?x=1":  "https://example.com/pricing?x=1",
		"https://www.example.com/pricing?x=1": "https://example.com/pricing?x=1",
		"http://old.localhost/":               "https://example.com/",
		"http://old-docs.localhost/intro":     "http://docs.localhost/v2/intro",
	} {
		rec := httptest.NewRecorder()
		d.px.serveHTTP(rec, httptest.NewRequest("GET", target, nil))
		if rec.Code != http.StatusPermanentRedirect || rec.Header().Get("Location") != want {
			t.Errorf("%s: %d %s, want %s", target, rec.Code, rec.Header().Get("Location"), want)
		}
	}
}

func TestRedirectRules(t *testing.T) {
	d := testDaemon(t)
	save := func(sv *api.Service) error {
		sv.Source, sv.Image, sv.Port = "image", "x", 1
		return d.st.saveService(sv, true, false)
	}
	if err := save(&api.Service{Name: "a", Domains: []*api.Domain{{Host: "a.com"}, {Host: "shared.com", Path: "/a"}}, Redirects: []*api.Domain{{Host: "www.a.com"}}}); err != nil {
		t.Fatal(err)
	}
	if err := save(&api.Service{Name: "b", Domains: []*api.Domain{{Host: "shared.com", Path: "/b"}}}); err != nil {
		t.Fatalf("two services on one host with different paths: %v", err)
	}
	for name, sv := range map[string]*api.Service{
		"redirect without a domain":      {Name: "c1", Redirects: []*api.Domain{{Host: "c1.com"}}},
		"redirect on another's domain":   {Name: "c2", Domains: []*api.Domain{{Host: "c2.com"}}, Redirects: []*api.Domain{{Host: "a.com"}}},
		"domain on another's redirect":   {Name: "c3", Domains: []*api.Domain{{Host: "www.a.com"}}},
		"redirect on another's redirect": {Name: "c4", Domains: []*api.Domain{{Host: "c4.com"}}, Redirects: []*api.Domain{{Host: "www.a.com"}}},
	} {
		if err := save(sv); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
	if sv, _ := d.st.service("a"); len(sv.Redirects) != 1 || sv.Redirects[0].Host != "www.a.com" {
		t.Fatalf("redirects not stored: %v", sv.Redirects)
	}
	// redirects go to the first domain as the user ordered them, not alphabetically
	save(&api.Service{Name: "z", Domains: []*api.Domain{{Host: "z.com"}, {Host: "api.z.com"}}})
	if sv, _ := d.st.service("z"); sv.Domains[0].Host != "z.com" {
		t.Fatalf("domain order: %v", sv.Domains)
	}
}

func TestTailBuildLog(t *testing.T) {
	d := testDaemon(t)
	d.st.saveService(&api.Service{Name: "web", Source: "image", Image: "x"}, true, false)
	dep := &api.Deployment{Service: "web", Status: "building", Started: 1}
	d.st.addDeployment(dep)
	path := filepath.Join(d.dir, "logs", strconv.FormatInt(dep.Id, 10)+".log")
	os.WriteFile(path, []byte("one\ntw"), 0o600)
	go func() {
		time.Sleep(400 * time.Millisecond)
		f, _ := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
		f.WriteString("o\nthree\n")
		f.Close()
		dep.Status, dep.Finished = "live", 2
		d.st.saveDeployment(dep)
	}()
	var lines []string
	err := d.tailBuildLog(context.Background(), dep.Id, true, func(l string) error { lines = append(lines, l); return nil })
	if err != nil || strings.Join(lines, ",") != "one,two,three" {
		t.Fatalf("got %q %v", lines, err)
	}
}

func keyMsg(s string) tea.KeyMsg {
	switch s {
	case " ":
		return tea.KeyMsg{Type: tea.KeySpace, Runes: []rune(" ")}
	case "enter":
		return tea.KeyMsg{Type: tea.KeyEnter}
	case "esc":
		return tea.KeyMsg{Type: tea.KeyEscape}
	case "ctrl+d":
		return tea.KeyMsg{Type: tea.KeyCtrlD}
	}
	return tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(s)}
}

func TestVimMotions(t *testing.T) {
	m := newModel(nil)
	m.h, m.list = 14, &api.ServiceList{}
	for i := range 30 {
		m.list.Services = append(m.list.Services, &api.Service{Name: "svc" + strconv.Itoa(i)})
	}
	press := func(keys ...string) tea.Cmd {
		var cmd tea.Cmd
		for _, k := range keys {
			_, cmd = m.Update(keyMsg(k))
		}
		return cmd
	}
	press("5", "j")
	if m.cursor != 5 {
		t.Fatalf("5j: cursor %d", m.cursor)
	}
	press("k")
	press("G")
	if m.cursor != 29 {
		t.Fatalf("G: cursor %d", m.cursor)
	}
	if cmd := press("g"); cmd == nil || m.keys != "g" {
		t.Fatal("g should wait for the rest of the sequence")
	}
	press("g")
	if m.cursor != 0 || m.keys != "" {
		t.Fatalf("gg: cursor %d keys %q", m.cursor, m.keys)
	}
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("3j")})
	if m.cursor != 3 {
		t.Fatalf("3j delivered in one read: cursor %d", m.cursor)
	}
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("gg")})
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune(":"), Alt: true})
	if m.mode != command {
		t.Fatal("esc followed by : in one read should open the command line")
	}
	m.Update(keyMsg("esc"))
	press("ctrl+d")
	if m.cursor != m.bodyHeight()/2 {
		t.Fatalf("ctrl-d: cursor %d", m.cursor)
	}
	press("1", "2", "j")
	if m.cursor != m.bodyHeight()/2+12 {
		t.Fatalf("12j: cursor %d", m.cursor)
	}
	press("/")
	if m.mode != command {
		t.Fatal("/ should open the search line")
	}
	for _, r := range "svc2" {
		press(string(r))
	}
	press("enter")
	if got := m.list.Services[m.cursor].Name; !strings.HasPrefix(got, "svc2") {
		t.Fatalf("search landed on %s", got)
	}
	before := m.cursor
	press("n")
	if m.cursor == before {
		t.Fatal("n did not move to the next match")
	}
	press(":")
	for _, r := range "bogus" {
		press(string(r))
	}
	press("enter")
	if !m.isErr || !strings.Contains(m.msg, "E492") {
		t.Fatalf("unknown command message: %q", m.msg)
	}
	press("d")
	if m.keys != "d" {
		t.Fatal("d should wait for dd")
	}
	press("d")
	if m.mode != insert || !strings.HasPrefix(m.label, "type svc") {
		t.Fatalf("dd should ask for the name, got mode %d label %q", m.mode, m.label)
	}
	press("s", "v", "enter")
	if m.mode != normal || !strings.HasPrefix(m.msg, "not deleted") {
		t.Fatalf("a wrong name should not delete: %q", m.msg)
	}
	press("d", "d", "s", "v", "c", "esc")
	if m.msg != "cancelled" {
		t.Fatalf("esc should cancel: %q", m.msg)
	}
	press("d", "d")
	for _, r := range m.serviceAt(m.cursor) {
		press(string(r))
	}
	if cmd := press("enter"); cmd == nil {
		t.Fatal("typing the name should delete")
	}
}

func TestServiceDraftEditing(t *testing.T) {
	sv := &api.Service{Name: "web", Source: "image", Image: "nginx", Port: 80}
	m := newModel(nil)
	m.screen, m.name, m.base, m.draft, m.tab = "service", "web", sv, config(sv), 3
	press := func(keys ...string) {
		for _, k := range keys {
			m.Update(keyMsg(k))
		}
	}
	press("o")
	for _, r := range "API_KEY=abc" {
		press(string(r))
	}
	press("esc")
	if len(m.draft.Env) != 1 || m.draft.Env[0].Key != "API_KEY" || m.draft.Env[0].Value != "abc" || !m.unsaved() {
		t.Fatalf("env after o: %+v", m.draft.Env)
	}
	press("b")
	if !m.draft.Env[0].Build {
		t.Fatal("b should mark the variable as build-time")
	}
	press("u", "u")
	if len(m.draft.Env) != 0 || m.unsaved() {
		t.Fatalf("uu should undo both edits: %+v", m.draft.Env)
	}
	m.Update(tea.KeyMsg{Type: tea.KeyCtrlR})
	if len(m.draft.Env) != 1 || m.draft.Env[0].Build {
		t.Fatalf("first redo: %+v", m.draft.Env)
	}
	m.Update(tea.KeyMsg{Type: tea.KeyCtrlR})
	if len(m.draft.Env) != 1 || !m.draft.Env[0].Build {
		t.Fatalf("redo: %+v", m.draft.Env)
	}
	press("d", "d")
	if len(m.draft.Env) != 0 {
		t.Fatal("dd should delete the row")
	}
	press(":")
	for _, r := range "domain add app.example.com/api" {
		press(string(r))
	}
	press("enter")
	if len(m.draft.Domains) != 1 || m.draft.Domains[0].Host != "app.example.com" || m.draft.Domains[0].Path != "/api" {
		t.Fatalf("domains: %+v", m.draft.Domains)
	}
	press(":", "q", "enter")
	if !strings.Contains(m.msg, "E37") {
		t.Fatalf(":q with unsaved changes should refuse, got %q", m.msg)
	}
}

func TestLeavingLogsDropsStaleLines(t *testing.T) {
	sv := &api.Service{Name: "web", Source: "image", Image: "nginx", Port: 80}
	m := newModel(nil)
	m.screen, m.name, m.base, m.draft, m.tab = "service", "web", sv, config(sv), 2
	_, cancel := context.WithCancel(context.Background())
	m.logCancel, m.follow = cancel, true
	gen := m.logGen
	m.Update(tea.KeyMsg{Type: tea.KeyCtrlL})
	if tabs[m.tab] != "env" {
		t.Fatalf("ctrl-l: tab %s", tabs[m.tab])
	}
	m.Update(logsMsg{gen: gen, lines: make([]string, 500)})
	m.Update(logsMsg{gen: gen, done: true})
	if m.cursor != 0 || m.offset != 0 || m.msg == "end of log" {
		t.Fatalf("stale log stream leaked into env: cursor %d offset %d msg %q", m.cursor, m.offset, m.msg)
	}
}

func TestRenameServiceKeepsVolumes(t *testing.T) {
	d := testDaemon(t)
	sv := &api.Service{
		Name: "postgres", Source: "image", Image: "postgres:17", Port: 5432,
		Env:     []*api.EnvVar{{Key: "POSTGRES_PASSWORD", Value: "secret"}},
		Domains: []*api.Domain{{Host: "db.example.com"}},
		Volumes: []*api.Volume{{Name: "data", Path: "/var/lib/postgresql/data"}},
	}
	if err := d.st.saveService(sv, true, false); err != nil {
		t.Fatal(err)
	}
	dep := &api.Deployment{Service: "postgres", Image: "bumboat/postgres:1", Status: "live", Started: 1}
	if err := d.st.addDeployment(dep); err != nil {
		t.Fatal(err)
	}
	d.st.setLive("postgres", dep.Id)

	if err := d.st.renameService("postgres", "Bad Name"); err == nil {
		t.Fatal("renamed to an invalid name")
	}
	if err := d.st.renameService("postgres", "db"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.st.service("postgres"); err == nil {
		t.Fatal("old name still exists")
	}
	got, err := d.st.service("db")
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Env) != 1 || got.Env[0].Value != "secret" || len(got.Domains) != 1 || got.Live == nil || got.Live.Image != "bumboat/db:1" {
		t.Fatalf("renamed service lost its data: %+v", got)
	}
	if v := got.Volumes[0]; v.Docker != "bumboat-postgres-data" {
		t.Fatalf("volume moved to %q", v.Docker)
	}
	if err := d.st.saveService(got, false, false); err != nil || got.Volumes[0].Docker != "bumboat-postgres-data" {
		t.Fatalf("saving changed the volume to %q: %v", got.Volumes[0].Docker, err)
	}

	fresh := &api.Service{Name: "postgres", Source: "image", Image: "postgres:17", Volumes: []*api.Volume{{Name: "data", Path: "/data"}}}
	if err := d.st.saveService(fresh, true, false); err != nil {
		t.Fatal(err)
	}
	if fresh.Volumes[0].Docker != "bumboat-postgres-data-2" {
		t.Fatalf("new service reused the renamed one's volume: %q", fresh.Volumes[0].Docker)
	}
	if err := d.st.renameService("db", "postgres"); err == nil {
		t.Fatal("renamed onto an existing service")
	}
}

func TestTemplates(t *testing.T) {
	d := testDaemon(t)
	want := map[string]string{
		"postgres": "postgres://postgres:pw@postgres:5432/postgres",
		"mariadb":  "mysql://root:pw@mariadb:3306",
		"mongodb":  "mongodb://root:pw@mongodb:27017",
		"redis":    "redis://:pw@redis:6379",
		"rustfs":   "http://rustfs:9000 (access key admin, secret key pw)",
	}
	for _, tmpl := range templates {
		sv := tmpl.service(tmpl.name, "pw")
		if err := d.st.saveService(sv, true, false); err != nil {
			t.Fatalf("%s: %v", tmpl.name, err)
		}
		if got := connectionURL(sv, true); got != want[tmpl.name] {
			t.Errorf("%s: url %q, want %q", tmpl.name, got, want[tmpl.name])
		}
		if got := connectionURL(sv, false); strings.Contains(got, "pw") {
			t.Errorf("%s: masked url shows the password: %q", tmpl.name, got)
		}
	}
	if p := password(); len(p) != 24 || strings.ContainsAny(p, " $") {
		t.Fatalf("password %q", p)
	}
}

func TestVolumeBackupRoundTrip(t *testing.T) {
	// shaped like docker's archive of /var/lib/data: entries start with "data/"
	var inner bytes.Buffer
	tw := tar.NewWriter(&inner)
	uid, gid := os.Getuid(), os.Getgid()
	for _, e := range []struct {
		h    tar.Header
		body string
	}{
		{tar.Header{Name: "data/", Typeflag: tar.TypeDir, Mode: 0o750}, ""},
		{tar.Header{Name: "data/sub/", Typeflag: tar.TypeDir, Mode: 0o700}, ""},
		{tar.Header{Name: "data/sub/a.txt", Typeflag: tar.TypeReg, Mode: 0o640}, "hello"},
		{tar.Header{Name: "data/link", Typeflag: tar.TypeSymlink, Linkname: "sub/a.txt"}, ""},
		{tar.Header{Name: "data/hard", Typeflag: tar.TypeLink, Linkname: "data/sub/a.txt"}, ""},
	} {
		e.h.Uid, e.h.Gid, e.h.Size, e.h.ModTime = uid, gid, int64(len(e.body)), time.Unix(1700000000, 0)
		tw.WriteHeader(&e.h)
		tw.Write([]byte(e.body))
	}
	tw.Close()

	var outer bytes.Buffer
	ow := tar.NewWriter(&outer)
	if err := copyVolume(ow, tar.NewReader(&inner), "volumes/bumboat-db-data"); err != nil {
		t.Fatal(err)
	}
	ow.Close()

	mount := t.TempDir()
	tr := tar.NewReader(&outer)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		inside := strings.TrimPrefix(h.Name, "volumes/bumboat-db-data/")
		if inside == h.Name {
			t.Fatalf("entry %q not under the volume prefix", h.Name)
		}
		target, err := safeJoin(mount, inside)
		if err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeLink {
			h.Linkname, _ = safeJoin(mount, strings.TrimPrefix(h.Linkname, "volumes/bumboat-db-data/"))
		}
		if err := extract(tr, h, target); err != nil {
			t.Fatalf("%s: %v", h.Name, err)
		}
	}
	for path, want := range map[string]string{"sub/a.txt": "hello", "link": "hello", "hard": "hello"} {
		if b, err := os.ReadFile(filepath.Join(mount, path)); err != nil || string(b) != want {
			t.Errorf("%s: %q %v", path, b, err)
		}
	}
	if info, _ := os.Stat(filepath.Join(mount, "sub/a.txt")); info.Mode().Perm() != 0o640 || !info.ModTime().Equal(time.Unix(1700000000, 0)) {
		t.Errorf("a.txt mode %v time %v", info.Mode(), info.ModTime())
	}
	if info, _ := os.Stat(filepath.Join(mount, "sub")); info.Mode().Perm() != 0o700 {
		t.Errorf("sub mode %v", info.Mode())
	}
	if _, err := safeJoin(mount, "../../etc/passwd"); err == nil {
		t.Error("a path escaping the volume was accepted")
	}
}
