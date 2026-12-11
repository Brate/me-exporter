package main

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"

	"gopkg.in/yaml.v3"

	"me_exporter/config"
)

// fakeME is a Dell ME controller with the API commands that the CLI uses.
type fakeME struct {
	t        *testing.T
	srv      *httptest.Server
	mu       sync.Mutex
	users    map[string]*fakeUser
	sessions map[string]string // session key -> user name
	keys     []string          // every session key given out
	commands []string          // first two path segments of each command
	exits    int
	// echoErrors makes create and set fail with a message that repeats the command.
	echoErrors bool
}

type fakeUser struct {
	password, roles, interfaces string
}

func newFakeME(t *testing.T) *fakeME {
	f := &fakeME{t: t, users: map[string]*fakeUser{}, sessions: map[string]string{}}
	f.srv = httptest.NewTLSServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.srv.Close)
	return f
}

// address is host:port, as an operator gives it on the command line.
func (f *fakeME) address() string { return strings.TrimPrefix(f.srv.URL, "https://") }
func (f *fakeME) apiURL() string  { return f.srv.URL + "/api" }

func (f *fakeME) addUser(name, password, roles, interfaces string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.users[name] = &fakeUser{password: password, roles: roles, interfaces: interfaces}
}

func (f *fakeME) user(name string) *fakeUser {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.users[name]
}

func (f *fakeME) openSessions() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.sessions)
}

func (f *fakeME) seen(prefix string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.commands {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

func (f *fakeME) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Header.Get("dataType") != "json" {
		http.Error(w, "dataType header missing", http.StatusBadRequest)
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/api/"), "/")
	if len(parts) >= 2 {
		f.commands = append(f.commands, parts[0]+"/"+parts[1])
	} else {
		f.commands = append(f.commands, parts[0])
	}

	if parts[0] == "login" && len(parts) == 2 {
		for name, u := range f.users {
			if loginHash(name, u.password) == parts[1] {
				key := randomHex(16)
				f.sessions[key] = name
				f.keys = append(f.keys, key)
				writeStatus(w, 0, key)
				return
			}
		}
		writeStatus(w, 2, "Authentication Unsuccessful")
		return
	}
	caller, ok := f.sessions[r.Header.Get("sessionKey")]
	if !ok {
		writeStatus(w, 1, "Invalid sessionkey")
		return
	}
	isManage := strings.Contains(f.users[caller].roles, "manage")
	cmd := strings.Join(parts, " ")
	switch {
	case cmd == "exit":
		delete(f.sessions, r.Header.Get("sessionKey"))
		f.exits++
		writeStatus(w, 0, "The user has been logged out.")
	case cmd == "show users":
		type user map[string]string
		var list []user
		for name, u := range f.users {
			has := func(i string) string {
				if strings.Contains(","+u.interfaces+",", ","+i+",") {
					return "x"
				}
				return ""
			}
			list = append(list, user{"username": name, "roles": u.roles, "user-type": "Standard",
				"interface-access-WBI": has("wbi"), "interface-access-CLI": has("cli"),
				"interface-access-FTP": has("ftp"), "interface-access-SMIS": has("smis"), "interface-access-SNMP": ""})
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"users": list, "status": []map[string]any{statusObj(0, "Command completed successfully.")}})
	case strings.HasPrefix(cmd, "create user "):
		if f.echoErrors || !isManage {
			writeStatus(w, 1, "Error: The command is not valid: "+cmd)
			return
		}
		kv, name := map[string]string{}, ""
		args := parts[2:]
		for i := 0; i < len(args); i++ {
			switch args[i] {
			case "interfaces", "password", "roles":
				kv[args[i]] = args[i+1]
				i++
			default:
				if i != len(args)-1 {
					writeStatus(w, 1, "Error: name must be last")
					return
				}
				name = args[i]
			}
		}
		if _, exists := f.users[name]; exists || name == "" || kv["password"] == "" {
			writeStatus(w, 1, "Error: The user cannot be created.")
			return
		}
		f.users[name] = &fakeUser{password: kv["password"], roles: kv["roles"], interfaces: kv["interfaces"]}
		writeStatus(w, 0, "Command completed successfully.")
	case strings.HasPrefix(cmd, "set user password "):
		if f.echoErrors || !isManage || len(parts) != 5 {
			writeStatus(w, 1, "Error: The command is not valid: "+cmd)
			return
		}
		u, ok := f.users[parts[4]]
		if !ok {
			writeStatus(w, 1, "Error: The user was not found.")
			return
		}
		u.password = parts[3]
		writeStatus(w, 0, "Command completed successfully.")
	default:
		f.t.Errorf("fake ME: unknown command %q", parts[0])
		writeStatus(w, 1, "Error: unknown command")
	}
}

func statusObj(code int, msg string) map[string]any {
	return map[string]any{"response-type": "Success", "response-type-numeric": code, "response": msg, "return-code": code}
}

func writeStatus(w io.Writer, code int, msg string) {
	_ = json.NewEncoder(w).Encode(map[string]any{"status": []map[string]any{statusObj(code, msg)}})
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// testPassword builds a password that meets the controller rules. Tests make
// passwords at run time, so the source holds no credential.
func testPassword() string {
	return "Tq" + randomHex(4) + "-Z9"
}

type fakeTerm struct {
	lines, secrets []string
	prompts        []string
}

func (t *fakeTerm) ReadLine(prompt string) (string, error) {
	t.prompts = append(t.prompts, prompt)
	if len(t.lines) == 0 {
		return "", io.EOF
	}
	v := t.lines[0]
	t.lines = t.lines[1:]
	return v, nil
}

func (t *fakeTerm) ReadSecret(prompt string) (string, error) {
	t.prompts = append(t.prompts, prompt)
	if len(t.secrets) == 0 {
		return "", io.EOF
	}
	v := t.secrets[0]
	t.secrets = t.secrets[1:]
	return v, nil
}

type result struct {
	code           int
	stdout, stderr string
}

func run(term *fakeTerm, env map[string]string, args ...string) result {
	if term == nil {
		term = &fakeTerm{}
	}
	var out, errOut bytes.Buffer
	code := runCLI(args, term, func(k string) string { return env[k] }, &out, &errOut)
	return result{code, out.String(), errOut.String()}
}

// withAdmin adds a manage-role user to f and returns the environment that logs in with it.
func withAdmin(f *fakeME) map[string]string {
	pw := testPassword()
	f.addUser("manage", pw, "monitor,manage", "wbi,cli,ftp,smis")
	return map[string]string{"ME_ADMIN_USER": "manage", "ME_ADMIN_PASSWORD": pw}
}

// assertClean fails if text holds a secret, a session key or a login path.
func assertClean(t *testing.T, f *fakeME, r result, secrets ...string) {
	t.Helper()
	text := r.stdout + r.stderr
	f.mu.Lock()
	keys := append([]string(nil), f.keys...)
	f.mu.Unlock()
	for _, s := range append(secrets, keys...) {
		if s != "" && strings.Contains(text, s) {
			t.Errorf("output holds a secret:\n%s", text)
		}
	}
	for _, s := range []string{"/login/", "/create/", "/set/", "/api"} {
		if strings.Contains(text, s) {
			t.Errorf("output holds an API path %q:\n%s", s, text)
		}
	}
}

func readEntries(t *testing.T, path string) []config.AuthEntry {
	t.Helper()
	buf, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var cfg config.Config
	if err := yaml.Unmarshal(buf, &cfg); err != nil {
		t.Fatalf("auth file does not parse: %v", err)
	}
	return cfg.Instances
}

func writeFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "me-auth.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestShowListsUsersAndLogsOut(t *testing.T) {
	f := newFakeME(t)
	env := withAdmin(f)
	f.addUser("ro_prometheus", testPassword(), "monitor", "wbi,cli")

	r := run(nil, env, "show", f.address())
	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.stderr)
	}
	lines := strings.Split(strings.TrimSpace(r.stdout), "\n")
	if fields := strings.Fields(lines[0]); strings.Join(fields, " ") != "USERNAME ROLES INTERFACES TYPE" {
		t.Errorf("header = %q", lines[0])
	}
	if !regexp.MustCompile(`ro_prometheus\s+monitor\s+wbi,cli\s+Standard`).MatchString(r.stdout) {
		t.Errorf("user row missing:\n%s", r.stdout)
	}
	if f.openSessions() != 0 || f.exits != 1 {
		t.Errorf("open sessions = %d, exits = %d; want 0 and 1", f.openSessions(), f.exits)
	}
	assertClean(t, f, r, env["ME_ADMIN_PASSWORD"], loginHash("manage", env["ME_ADMIN_PASSWORD"]))
}

func TestShowAsksForUnsetAdminLogin(t *testing.T) {
	f := newFakeME(t)
	env := withAdmin(f)
	term := &fakeTerm{lines: []string{"manage"}, secrets: []string{env["ME_ADMIN_PASSWORD"]}}

	r := run(term, nil, "show", f.address())
	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.stderr)
	}
	want := []string{"Manage-role user: ", "Manage-role password: "}
	if strings.Join(term.prompts, "|") != strings.Join(want, "|") {
		t.Errorf("prompts = %q, want %q", term.prompts, want)
	}
}

func TestShowWrongAdminPasswordFails(t *testing.T) {
	f := newFakeME(t)
	env := withAdmin(f)
	wrong := testPassword()
	env["ME_ADMIN_PASSWORD"] = wrong

	r := run(nil, env, "show", f.address())
	if r.code != 1 || !strings.Contains(r.stderr, "manage-role login: Authentication Unsuccessful") {
		t.Fatalf("exit %d, stderr %q", r.code, r.stderr)
	}
	assertClean(t, f, r, wrong, loginHash("manage", wrong))
}

func TestAddCreatesUserAndWritesFile(t *testing.T) {
	f := newFakeME(t)
	env := withAdmin(f)
	pw := testPassword()
	env["ME_PASSWORD"] = pw
	path := filepath.Join(t.TempDir(), "me-auth.yaml")

	r := run(nil, env, "add", "--file", path, f.address())
	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.stderr)
	}
	u := f.user(defaultUser)
	if u == nil || u.password != pw || u.roles != "monitor" || u.interfaces != "wbi,cli" {
		t.Fatalf("controller user = %+v", u)
	}
	got := readEntries(t, path)
	want := config.AuthEntry{Instance: f.address(), Url: f.apiURL(), Hash: loginHash(defaultUser, pw)}
	if len(got) != 1 || got[0] != want {
		t.Errorf("entries = %+v, want %+v", got, want)
	}
	if st, err := os.Stat(path); err != nil || st.Mode().Perm() != 0o600 {
		t.Errorf("file mode = %v, %v; want 0600", st.Mode().Perm(), err)
	}
	if !strings.Contains(r.stdout, reloadHint) {
		t.Errorf("no reload hint:\n%s", r.stdout)
	}
	if f.openSessions() != 0 || f.exits != 2 {
		t.Errorf("open sessions = %d, exits = %d; want 0 and 2", f.openSessions(), f.exits)
	}
	assertClean(t, f, r, pw, want.Hash, env["ME_ADMIN_PASSWORD"])
	if leftovers, _ := filepath.Glob(filepath.Join(filepath.Dir(path), ".*tmp*")); len(leftovers) != 0 {
		t.Errorf("temporary files left: %v", leftovers)
	}
}

func TestAddKeepsCommentsOrderAndOtherFields(t *testing.T) {
	f := newFakeME(t)
	env := withAdmin(f)
	pw := testPassword()
	env["ME_PASSWORD"] = pw
	oldHash := loginHash("old", testPassword())
	path := writeFile(t, "# Brate ME auth file\n---\nauth:\n  # first controller\n  - instance: other\n    url: https://other.invalid/api\n    hash: "+oldHash+"\n    disable_keep_alive: true # old firmware\n")

	r := run(nil, env, "add", "--file", path, f.address())
	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.stderr)
	}
	buf, _ := os.ReadFile(path)
	for _, s := range []string{"# Brate ME auth file", "# first controller", "# old firmware"} {
		if !strings.Contains(string(buf), s) {
			t.Errorf("comment %q lost:\n%s", s, buf)
		}
	}
	got := readEntries(t, path)
	if len(got) != 2 || got[0].Instance != "other" || !got[0].DisableKeepAlive || got[0].Hash != oldHash || got[1].Instance != f.address() {
		t.Errorf("entries = %+v", got)
	}
}

func TestAddRefusesExistingUser(t *testing.T) {
	f := newFakeME(t)
	env := withAdmin(f)
	f.addUser(defaultUser, testPassword(), "monitor", "wbi")
	env["ME_PASSWORD"] = testPassword()
	path := filepath.Join(t.TempDir(), "me-auth.yaml")

	r := run(nil, env, "add", "--file", path, f.address())
	if r.code != 1 || !strings.Contains(r.stderr, "Use passwd") {
		t.Fatalf("exit %d, stderr %q", r.code, r.stderr)
	}
	if f.seen("create/") != 0 {
		t.Error("add sent create user for an existing user")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Error("add wrote the file after a failure")
	}
	if f.openSessions() != 0 {
		t.Error("manage-role session not closed")
	}
}

func TestAddRejectsBadPasswordBeforeController(t *testing.T) {
	f := newFakeME(t)
	env := withAdmin(f)
	for _, pw := range []string{"short", strings.ToLower(testPassword()), testPassword() + "/x", testPassword() + ",", testPassword() + " "} {
		env["ME_PASSWORD"] = pw
		r := run(nil, env, "add", "--file", filepath.Join(t.TempDir(), "a.yaml"), f.address())
		if r.code != 1 || !strings.Contains(r.stderr, "password") {
			t.Errorf("password %q: exit %d, stderr %q", pw, r.code, r.stderr)
		}
	}
	if n := len(f.commands); n != 0 {
		t.Errorf("controller got %d commands, want 0", n)
	}
}

func TestAddAsksTwiceForPassword(t *testing.T) {
	f := newFakeME(t)
	env := withAdmin(f)
	pw := testPassword()
	path := filepath.Join(t.TempDir(), "me-auth.yaml")

	r := run(&fakeTerm{secrets: []string{pw, pw + "x"}}, env, "add", "--file", path, f.address())
	if r.code != 1 || !strings.Contains(r.stderr, "passwords do not match") {
		t.Fatalf("exit %d, stderr %q", r.code, r.stderr)
	}

	term := &fakeTerm{secrets: []string{pw, pw}}
	r = run(term, env, "add", "--user", "ro_test", "--file", path, f.address())
	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.stderr)
	}
	if u := f.user("ro_test"); u == nil || u.password != pw {
		t.Errorf("controller user = %+v", u)
	}
	if term.prompts[0] != "New password for ro_test: " {
		t.Errorf("prompts = %q", term.prompts)
	}
}

func TestAddRedactsControllerMessage(t *testing.T) {
	f := newFakeME(t)
	env := withAdmin(f)
	pw := testPassword()
	env["ME_PASSWORD"] = pw
	f.echoErrors = true

	r := run(nil, env, "--debug", "add", "--file", filepath.Join(t.TempDir(), "a.yaml"), f.address())
	if r.code != 1 || !strings.Contains(r.stderr, "<redacted>") {
		t.Fatalf("exit %d, stderr %q", r.code, r.stderr)
	}
	if !strings.Contains(r.stderr, "debug: GET create user: 200 OK") {
		t.Errorf("no debug line for create user:\n%s", r.stderr)
	}
	assertClean(t, f, r, pw, loginHash(defaultUser, pw), env["ME_ADMIN_PASSWORD"])
}

func TestPasswdChangesPasswordAndHash(t *testing.T) {
	f := newFakeME(t)
	env := withAdmin(f)
	old := testPassword()
	f.addUser(defaultUser, old, "monitor", "wbi,cli")
	path := writeFile(t, "auth:\n  # monitored\n  - instance: "+f.address()+"\n    url: "+f.apiURL()+"\n    hash: "+loginHash(defaultUser, old)+"\n    disable_keep_alive: true\n")
	pw := testPassword()
	env["ME_PASSWORD"] = pw

	r := run(nil, env, "passwd", "--file", path, f.address())
	if r.code != 0 {
		t.Fatalf("exit %d: %s", r.code, r.stderr)
	}
	if u := f.user(defaultUser); u.password != pw {
		t.Error("controller password not changed")
	}
	got := readEntries(t, path)
	if len(got) != 1 || got[0].Hash != loginHash(defaultUser, pw) || !got[0].DisableKeepAlive || got[0].Url != f.apiURL() {
		t.Errorf("entries = %+v", got)
	}
	if buf, _ := os.ReadFile(path); !strings.Contains(string(buf), "# monitored") {
		t.Errorf("comment lost:\n%s", buf)
	}
	if !strings.Contains(r.stdout, reloadHint) || f.openSessions() != 0 {
		t.Errorf("stdout %q, open sessions %d", r.stdout, f.openSessions())
	}
	assertClean(t, f, r, pw, old, loginHash(defaultUser, pw), loginHash(defaultUser, old))
}

func TestPasswdRefusesUserWithoutMonitorRole(t *testing.T) {
	f := newFakeME(t)
	env := withAdmin(f)
	adminPW := env["ME_ADMIN_PASSWORD"]
	path := writeFile(t, "auth:\n  - instance: "+f.address()+"\n    url: "+f.apiURL()+"\n    hash: "+loginHash("x", "y")+"\n")
	env["ME_PASSWORD"] = testPassword()

	r := run(nil, env, "passwd", "--user", "manage", "--file", path, f.address())
	if r.code != 1 || !strings.Contains(r.stderr, "role monitor only") {
		t.Fatalf("exit %d, stderr %q", r.code, r.stderr)
	}
	if f.user("manage").password != adminPW || f.seen("set/") != 0 {
		t.Error("passwd changed a manage-role user")
	}
}

func TestPasswdNeedsEntryInFile(t *testing.T) {
	f := newFakeME(t)
	env := withAdmin(f)
	env["ME_PASSWORD"] = testPassword()
	path := writeFile(t, "auth: []\n")

	r := run(nil, env, "passwd", "--file", path, f.address())
	if r.code != 1 || !strings.Contains(r.stderr, "is not in") || len(f.commands) != 0 {
		t.Fatalf("exit %d, stderr %q, commands %v", r.code, r.stderr, f.commands)
	}
}

func TestRemoveChangesFileOnly(t *testing.T) {
	h := loginHash("a", "b")
	path := writeFile(t, "# keep me\nauth:\n  - instance: a\n    url: https://a/api\n    hash: "+h+"\n  - instance: b\n    url: https://b/api\n    hash: "+h+"\n    disable_keep_alive: true\n")

	r := run(nil, nil, "remove", "--file", path, "a")
	if r.code != 0 || !strings.Contains(r.stdout, reloadHint) {
		t.Fatalf("exit %d, stdout %q, stderr %q", r.code, r.stdout, r.stderr)
	}
	got := readEntries(t, path)
	if len(got) != 1 || got[0].Instance != "b" || !got[0].DisableKeepAlive {
		t.Errorf("entries = %+v", got)
	}
	if buf, _ := os.ReadFile(path); !strings.Contains(string(buf), "# keep me") {
		t.Errorf("comment lost:\n%s", buf)
	}
	if r := run(nil, nil, "remove", "--file", path, "a"); r.code != 1 {
		t.Errorf("second remove: exit %d", r.code)
	}
}

func TestValidate(t *testing.T) {
	f := newFakeME(t)
	pw := testPassword()
	f.addUser(defaultUser, pw, "monitor", "wbi,cli")
	good := loginHash(defaultUser, pw)
	wrong := loginHash(defaultUser, testPassword())
	path := writeFile(t, fmt.Sprintf(`auth:
  - instance: %[1]s
    url: %[2]s
    hash: %[3]s
  - instance: wrong
    url: %[2]s
    hash: %[4]s
  - instance: wrong
    url: http://plain/api
    hash: NOTAHASH
`, f.address(), f.apiURL(), good, wrong))

	r := run(nil, nil, "validate", "--file", path)
	if r.code != 1 {
		t.Fatalf("exit %d, want 1:\n%s%s", r.code, r.stdout, r.stderr)
	}
	for _, want := range []string{
		"OK    " + f.address(),
		"FAIL  wrong: login: Authentication Unsuccessful",
		"FAIL  wrong: instance is a duplicate; url must be https://<host>/<path>; hash is not 64 lowercase hex characters",
	} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("missing %q in:\n%s", want, r.stdout)
		}
	}
	assertClean(t, f, r, good, wrong, pw)
	if f.openSessions() != 0 {
		t.Error("validate left a session open")
	}

	r = run(nil, nil, "validate", "--file", path, f.address())
	if r.code != 0 || strings.Contains(r.stdout, "wrong") {
		t.Errorf("validate one address: exit %d:\n%s%s", r.code, r.stdout, r.stderr)
	}
	if r := run(nil, nil, "validate", "--file", path, "missing"); r.code != 1 {
		t.Errorf("validate unknown address: exit %d", r.code)
	}
}

func TestValidateEmptyFileFails(t *testing.T) {
	for _, content := range []string{"", "auth: []\n", "auth:\n"} {
		r := run(nil, nil, "validate", "--file", writeFile(t, content))
		if r.code != 1 || !strings.Contains(r.stderr, "has no entries") {
			t.Errorf("%q: exit %d, stderr %q", content, r.code, r.stderr)
		}
	}
}

func TestValidateBadEntryTypeDoesNotQuoteValue(t *testing.T) {
	secret := randomHex(32)
	path := writeFile(t, "auth:\n  - instance: a\n    url: https://a/api\n    hash: x\n    disable_keep_alive: "+secret+"\n")
	r := run(nil, nil, "validate", "--file", path)
	if r.code != 1 || !strings.Contains(r.stderr, "entry 1 is not a valid auth entry") || strings.Contains(r.stderr, secret) {
		t.Errorf("exit %d, stderr %q", r.code, r.stderr)
	}
}

func TestLoginDoesNotFollowRedirect(t *testing.T) {
	var hits int
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		http.Redirect(w, r, "https://elsewhere.invalid/", http.StatusFound)
	}))
	defer srv.Close()
	h := loginHash("a", testPassword())
	err := newMEClient(srv.URL+"/api", false, nil).login(t.Context(), h)
	if err == nil || err.Error() != "login: HTTP 302" || hits != 1 {
		t.Errorf("err = %v, hits = %d", err, hits)
	}
}

func TestTransportErrorHidesURL(t *testing.T) {
	srv := httptest.NewTLSServer(http.NotFoundHandler())
	base := srv.URL + "/api"
	srv.Close()
	h := loginHash("a", testPassword())
	err := newMEClient(base, false, nil).login(t.Context(), h)
	if err == nil || strings.Contains(err.Error(), h) || strings.Contains(err.Error(), "/login/") {
		t.Errorf("err = %v", err)
	}
}

func TestUsageErrorsExitTwo(t *testing.T) {
	for _, args := range [][]string{
		{}, {"bogus"}, {"show"}, {"add"}, {"add", "--nope", "x"}, {"passwd", "a", "b"}, {"remove"}, {"validate", "a", "b"},
	} {
		if r := run(nil, nil, args...); r.code != 2 {
			t.Errorf("%q: exit %d, want 2 (stderr %q)", args, r.code, r.stderr)
		}
	}
	if r := run(nil, nil, "help"); r.code != 0 || !strings.Contains(r.stdout, "brate-dell-me add") {
		t.Errorf("help: exit %d", r.code)
	}
}

func TestIsCLICommand(t *testing.T) {
	for args, want := range map[string]bool{
		"show x": true, "--debug add x": true, "validate": true, "help": true,
		"hash": false, "-auth.file a": false, "--debug": false, "": false,
	} {
		if got := isCLICommand(strings.Fields(args)); got != want {
			t.Errorf("isCLICommand(%q) = %v, want %v", args, got, want)
		}
	}
}

func TestCheckPassword(t *testing.T) {
	ok := testPassword()
	if err := checkPassword(ok); err != nil {
		t.Errorf("valid password rejected: %v", err)
	}
	for _, bad := range []string{
		ok[:5], ok + strings.Repeat("a", 30), strings.ToUpper(ok), strings.ToLower(ok),
		strings.ReplaceAll(ok, "-", "x"), ok + "%", ok + "?", ok + "#", ok + ".", ok + "\\", ok + "é",
	} {
		if checkPassword(bad) == nil {
			t.Errorf("password %q accepted", bad)
		}
	}
}
