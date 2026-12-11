package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/url"
	"os"
	"regexp"
	"strings"
	"text/tabwriter"
	"time"
	"unicode"
	"unicode/utf8"

	"golang.org/x/term"

	"me_exporter/config"
)

const usageText = `brate-dell-me manages Dell ME monitoring accounts and /etc/brate/me-auth.yaml.

  brate-dell-me show <address>
  brate-dell-me add [--user name] [--file path] [--url url] <address>
  brate-dell-me passwd [--user name] [--file path] <address>
  brate-dell-me remove [--file path] <address>
  brate-dell-me validate [--file path] [address]
  brate-dell-me hash [-instance address] [-url url] [-user name]

--user defaults to ro_prometheus. --file defaults to /etc/brate/me-auth.yaml.
--url defaults to https://<address>/api.
add creates the user with role monitor and interfaces wbi,cli.
passwd changes the password of a user with role monitor only.
remove changes the file only. It does not delete the user on the controller.
--debug may be passed before or after the subcommand. It logs each controller
command to stderr, without passwords, hashes or URLs.
ME_ADMIN_USER and ME_ADMIN_PASSWORD give the manage-role login.
ME_PASSWORD gives the new password of the monitoring user.
The tool asks on the terminal for each value that is not set.
Without a subcommand, brate-dell-me runs the exporter.
`

const (
	defaultUser = "ro_prometheus"
	reloadHint  = "Reload the exporter: systemctl reload brate-dell-me"
)

var (
	hashPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
	userPattern = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,29}$`)
)

// isCLICommand tells if main must pass args to runCLI. --debug can come
// before the subcommand.
func isCLICommand(args []string) bool {
	for _, a := range args {
		if a == "--debug" || a == "-debug" {
			continue
		}
		switch a {
		case "show", "add", "passwd", "remove", "validate", "help":
			return true
		}
		return false
	}
	return false
}

// usageError makes runCLI exit with code 2.
type usageError struct{ msg string }

func (e usageError) Error() string { return e.msg }

// Term reads answers from the operator. Passwords are not echoed.
type Term interface {
	ReadLine(prompt string) (string, error)
	ReadSecret(prompt string) (string, error)
}

type stdTerm struct {
	in  *os.File
	r   *bufio.Reader
	out io.Writer
}

func newStdTerm(in *os.File, out io.Writer) *stdTerm {
	return &stdTerm{in: in, r: bufio.NewReader(in), out: out}
}

func (t *stdTerm) ReadLine(prompt string) (string, error) {
	_, _ = fmt.Fprint(t.out, prompt)
	line, err := t.r.ReadString('\n')
	if err != nil && line == "" {
		return "", err
	}
	return strings.TrimSpace(line), nil
}

// ReadSecret does not echo on a terminal. Without a terminal it reads one line.
func (t *stdTerm) ReadSecret(prompt string) (string, error) {
	fd := int(t.in.Fd())
	if !term.IsTerminal(fd) {
		_, _ = fmt.Fprint(t.out, prompt)
		line, err := t.r.ReadString('\n')
		if err != nil && line == "" {
			return "", err
		}
		return strings.TrimRight(line, "\r\n"), nil
	}
	_, _ = fmt.Fprint(t.out, prompt)
	b, err := term.ReadPassword(fd)
	_, _ = fmt.Fprintln(t.out)
	return string(b), err
}

type cli struct {
	term   Term
	getenv func(string) string
	stdout io.Writer
	stderr io.Writer
	debug  io.Writer // nil: no debug lines
}

// runCLI runs one subcommand and returns the exit code:
// 0 on success, 1 on an error, 2 on a usage error.
func runCLI(args []string, t Term, getenv func(string) string, stdout, stderr io.Writer) int {
	c := &cli{term: t, getenv: getenv, stdout: stdout, stderr: stderr}
	args = stripDebugFlag(args, func() { c.debug = stderr })
	if len(args) == 0 {
		_, _ = fmt.Fprint(stderr, usageText)
		return 2
	}
	ctx := context.Background()
	var err error
	switch args[0] {
	case "show":
		err = c.show(ctx, args[1:])
	case "add":
		err = c.add(ctx, args[1:])
	case "passwd":
		err = c.passwd(ctx, args[1:])
	case "remove":
		err = c.remove(args[1:])
	case "validate":
		err = c.validate(ctx, args[1:])
	case "help":
		_, _ = fmt.Fprint(stdout, usageText)
		return 0
	default:
		_, _ = fmt.Fprintf(stderr, "unknown command %q\n%s", args[0], usageText)
		return 2
	}
	var uerr usageError
	if errors.As(err, &uerr) {
		_, _ = fmt.Fprintf(stderr, "%s\n%s", err, usageText)
		return 2
	}
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "error:", err)
		return 1
	}
	return 0
}

func stripDebugFlag(args []string, on func()) []string {
	out := make([]string, 0, len(args))
	for _, a := range args {
		if a == "--debug" || a == "-debug" {
			on()
			continue
		}
		out = append(out, a)
	}
	return out
}

// parseArgs parses flags and checks that min to max addresses follow them.
func parseArgs(fs *flag.FlagSet, args []string, min, max int) ([]string, error) {
	fs.SetOutput(io.Discard)
	if err := fs.Parse(args); err != nil {
		return nil, usageError{fmt.Sprintf("%s: %v", fs.Name(), err)}
	}
	if n := fs.NArg(); n < min || n > max {
		if max == 1 && min == 1 {
			return nil, usageError{fs.Name() + " requires one address"}
		}
		return nil, usageError{fs.Name() + " takes at most one address"}
	}
	return fs.Args(), nil
}

func (c *cli) show(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("show", flag.ContinueOnError)
	rest, err := parseArgs(fs, args, 1, 1)
	if err != nil {
		return err
	}
	address := rest[0]
	base, err := defaultURL(address)
	if err != nil {
		return err
	}
	adminHash, err := c.adminLogin()
	if err != nil {
		return err
	}
	me := newMEClient(base, false, c.debug)
	if err := me.login(ctx, adminHash); err != nil {
		return fmt.Errorf("%s: manage-role %w", address, err)
	}
	defer me.logout(ctx)
	users, err := me.users(ctx)
	if err != nil {
		return fmt.Errorf("%s: %w", address, err)
	}
	w := tabwriter.NewWriter(c.stdout, 0, 0, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "USERNAME\tROLES\tINTERFACES\tTYPE")
	for _, u := range users {
		_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", u.Username, u.Roles, u.interfaces(), u.UserType)
	}
	return w.Flush()
}

func (c *cli) add(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("add", flag.ContinueOnError)
	user := fs.String("user", defaultUser, "monitoring user")
	file := fs.String("file", defaultAuthFile, "auth file")
	base := fs.String("url", "", "API URL")
	rest, err := parseArgs(fs, args, 1, 1)
	if err != nil {
		return err
	}
	address := rest[0]
	if err := checkUser(*user); err != nil {
		return err
	}
	if *base == "" {
		if *base, err = defaultURL(address); err != nil {
			return err
		}
	} else if err := checkURL(*base); err != nil {
		return err
	}
	af, err := loadAuthFile(*file, true)
	if err != nil {
		return err
	}
	if _, err := af.entries(); err != nil {
		return err
	}
	adminHash, err := c.adminLogin()
	if err != nil {
		return err
	}
	password, err := c.newPassword(*user)
	if err != nil {
		return err
	}

	me := newMEClient(*base, keepAliveOff(af, address), c.debug)
	if err := me.login(ctx, adminHash); err != nil {
		return fmt.Errorf("%s: manage-role %w", address, err)
	}
	users, err := me.users(ctx)
	if err == nil {
		if findUser(users, *user) != nil {
			err = fmt.Errorf("user %s exists on the controller. Use passwd to change its password", *user)
		} else {
			err = me.createMonitorUser(ctx, *user, password)
		}
	}
	me.logout(ctx)
	if err != nil {
		return fmt.Errorf("%s: %w", address, err)
	}
	_, _ = fmt.Fprintf(c.stdout, "Created user %s on %s.\n", *user, address)

	hash := loginHash(*user, password)
	if err := c.checkLogin(ctx, *base, keepAliveOff(af, address), hash); err != nil {
		return fmt.Errorf("%s: user %s was created, but its login failed, and %s was not changed: %w", address, *user, *file, err)
	}
	af.upsert(address, *base, hash)
	if err := af.save(); err != nil {
		return fmt.Errorf("user %s was created on %s, but %s was not changed: %w", *user, address, *file, err)
	}
	_, _ = fmt.Fprintf(c.stdout, "Updated %s.\n%s\n", *file, reloadHint)
	return nil
}

func (c *cli) passwd(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("passwd", flag.ContinueOnError)
	user := fs.String("user", defaultUser, "monitoring user")
	file := fs.String("file", defaultAuthFile, "auth file")
	rest, err := parseArgs(fs, args, 1, 1)
	if err != nil {
		return err
	}
	address := rest[0]
	if err := checkUser(*user); err != nil {
		return err
	}
	af, err := loadAuthFile(*file, false)
	if err != nil {
		return err
	}
	entries, err := af.entries()
	if err != nil {
		return err
	}
	entry := findEntry(entries, address)
	if entry == nil {
		return fmt.Errorf("%s is not in %s", address, *file)
	}
	if err := checkURL(entry.Url); err != nil {
		return fmt.Errorf("%s in %s: %w", address, *file, err)
	}
	adminHash, err := c.adminLogin()
	if err != nil {
		return err
	}
	password, err := c.newPassword(*user)
	if err != nil {
		return err
	}

	me := newMEClient(entry.Url, entry.DisableKeepAlive, c.debug)
	if err := me.login(ctx, adminHash); err != nil {
		return fmt.Errorf("%s: manage-role %w", address, err)
	}
	users, err := me.users(ctx)
	if err == nil {
		u := findUser(users, *user)
		switch {
		case u == nil:
			err = fmt.Errorf("user %s is not on the controller. Use add to create it", *user)
		case strings.TrimSpace(u.Roles) != "monitor":
			err = fmt.Errorf("user %s has roles %q. passwd changes users with role monitor only", *user, u.Roles)
		default:
			err = me.setPassword(ctx, *user, password)
		}
	}
	me.logout(ctx)
	if err != nil {
		return fmt.Errorf("%s: %w", address, err)
	}
	_, _ = fmt.Fprintf(c.stdout, "Changed the password of %s on %s.\n", *user, address)

	hash := loginHash(*user, password)
	if err := c.checkLogin(ctx, entry.Url, entry.DisableKeepAlive, hash); err != nil {
		return fmt.Errorf("%s: the password was changed, but the login failed, and %s was not changed: %w", address, *file, err)
	}
	af.setHash(address, hash)
	if err := af.save(); err != nil {
		return fmt.Errorf("the password was changed on %s, but %s was not changed: %w", address, *file, err)
	}
	_, _ = fmt.Fprintf(c.stdout, "Updated %s.\n%s\n", *file, reloadHint)
	return nil
}

func (c *cli) remove(args []string) error {
	fs := flag.NewFlagSet("remove", flag.ContinueOnError)
	file := fs.String("file", defaultAuthFile, "auth file")
	rest, err := parseArgs(fs, args, 1, 1)
	if err != nil {
		return err
	}
	af, err := loadAuthFile(*file, false)
	if err != nil {
		return err
	}
	if !af.remove(rest[0]) {
		return fmt.Errorf("%s is not in %s", rest[0], *file)
	}
	if err := af.save(); err != nil {
		return err
	}
	_, _ = fmt.Fprintf(c.stdout, "Removed %s from %s.\n%s\n", rest[0], *file, reloadHint)
	return nil
}

// validate checks the auth file, then tests the login of one entry or of all.
func (c *cli) validate(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("validate", flag.ContinueOnError)
	file := fs.String("file", defaultAuthFile, "auth file")
	rest, err := parseArgs(fs, args, 0, 1)
	if err != nil {
		return err
	}
	af, err := loadAuthFile(*file, false)
	if err != nil {
		return err
	}
	entries, err := af.entries()
	if err != nil {
		return err
	}
	if len(rest) == 1 && findEntry(entries, rest[0]) == nil {
		return fmt.Errorf("%s is not in %s", rest[0], *file)
	}

	failed := 0
	seen := map[string]bool{}
	for i, e := range entries {
		if len(rest) == 1 && e.Instance != rest[0] {
			continue
		}
		name := e.Instance
		if name == "" {
			name = fmt.Sprintf("entry %d", i+1)
		}
		var problems []string
		if e.Instance == "" {
			problems = append(problems, "instance is empty")
		} else if seen[e.Instance] {
			problems = append(problems, "instance is a duplicate")
		}
		seen[e.Instance] = true
		if err := checkURL(e.Url); err != nil {
			problems = append(problems, err.Error())
		}
		if !hashPattern.MatchString(e.Hash) {
			problems = append(problems, "hash is not 64 lowercase hex characters")
		}
		if len(problems) == 0 {
			if err := c.checkLogin(ctx, e.Url, e.DisableKeepAlive, e.Hash); err != nil {
				problems = append(problems, err.Error())
			}
		}
		if len(problems) > 0 {
			failed++
			_, _ = fmt.Fprintf(c.stdout, "FAIL  %s: %s\n", name, strings.Join(problems, "; "))
			continue
		}
		_, _ = fmt.Fprintf(c.stdout, "OK    %s\n", name)
	}
	if len(seen) == 0 {
		return fmt.Errorf("%s has no entries", *file)
	}
	if failed > 0 {
		return fmt.Errorf("%d of the checked entries failed", failed)
	}
	return nil
}

// checkLogin logs in with hash and logs out again.
func (c *cli) checkLogin(ctx context.Context, base string, keepAliveOff bool, hash string) error {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	me := newMEClient(base, keepAliveOff, c.debug)
	if err := me.login(ctx, hash); err != nil {
		return err
	}
	me.logout(ctx)
	return nil
}

// adminLogin returns the login hash of the manage-role user.
func (c *cli) adminLogin() (string, error) {
	user := c.getenv("ME_ADMIN_USER")
	var err error
	if user == "" {
		if user, err = c.term.ReadLine("Manage-role user: "); err != nil {
			return "", fmt.Errorf("read manage-role user: %w", err)
		}
	}
	password := c.getenv("ME_ADMIN_PASSWORD")
	if password == "" {
		if password, err = c.term.ReadSecret("Manage-role password: "); err != nil {
			return "", fmt.Errorf("read manage-role password: %w", err)
		}
	}
	if user == "" || password == "" {
		return "", errors.New("the manage-role user and password must not be empty")
	}
	return loginHash(user, password), nil
}

// newPassword returns the new password of user from ME_PASSWORD or from two prompts.
func (c *cli) newPassword(user string) (string, error) {
	password := c.getenv("ME_PASSWORD")
	if password == "" {
		var err error
		if password, err = c.term.ReadSecret("New password for " + user + ": "); err != nil {
			return "", fmt.Errorf("read password: %w", err)
		}
		again, err := c.term.ReadSecret("New password again: ")
		if err != nil {
			return "", fmt.Errorf("read password: %w", err)
		}
		if password != again {
			return "", errors.New("passwords do not match")
		}
	}
	return password, checkPassword(password)
}

// passwordSymbols are the symbols that a password can use. The password goes
// in the URL path, so the list leaves out symbols that need URL encoding and
// symbols that the controller does not accept.
const passwordSymbols = "-_~!@*=$"

// checkPassword applies the controller password rules before any change.
func checkPassword(p string) error {
	if n := utf8.RuneCountInString(p); n < 8 || n > 32 {
		return errors.New("the password must have 8 to 32 characters")
	}
	var upper, lower, digit, symbol bool
	for _, r := range p {
		switch {
		case r > unicode.MaxASCII:
			return errors.New("the password must use ASCII characters only")
		case unicode.IsUpper(r):
			upper = true
		case unicode.IsLower(r):
			lower = true
		case unicode.IsDigit(r):
			digit = true
		case strings.ContainsRune(passwordSymbols, r):
			symbol = true
		default:
			return fmt.Errorf("the password can use letters, digits and these symbols only: %s", passwordSymbols)
		}
	}
	if !upper || !lower || !digit || !symbol {
		return errors.New("the password must have an uppercase letter, a lowercase letter, a digit and a symbol")
	}
	return nil
}

func checkUser(name string) error {
	if !userPattern.MatchString(name) {
		return errors.New("the user name must have 1 to 29 letters, digits, '_', '.' or '-'")
	}
	return nil
}

func checkURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("url must be https://<host>/<path>")
	}
	return nil
}

func defaultURL(address string) (string, error) {
	base := "https://" + address + "/api"
	if address == "" || strings.ContainsAny(address, "/?#@ ") || checkURL(base) != nil {
		return "", fmt.Errorf("address %q is not a host name or an IP address", address)
	}
	return base, nil
}

func findUser(users []meUser, name string) *meUser {
	for i := range users {
		if users[i].Username == name {
			return &users[i]
		}
	}
	return nil
}

func keepAliveOff(af *authFile, instance string) bool {
	entries, err := af.entries()
	if err != nil {
		return false
	}
	if e := findEntry(entries, instance); e != nil {
		return e.DisableKeepAlive
	}
	return false
}

func findEntry(entries []config.AuthEntry, instance string) *config.AuthEntry {
	for i := range entries {
		if entries[i].Instance == instance {
			return &entries[i]
		}
	}
	return nil
}
