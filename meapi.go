package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"me_exporter/Me"
)

// meClient sends commands to the HTTPS API of one Dell ME controller.
// A request path can hold a login hash or a password. Errors and debug lines
// show a fixed label for each command and never the URL.
type meClient struct {
	base    string // for example https://<address>/api
	http    *http.Client
	session string
	debug   io.Writer // nil: no debug lines
}

func newMEClient(base string, disableKeepAlive bool, debug io.Writer) *meClient {
	return &meClient{
		base:  strings.TrimRight(base, "/"),
		debug: debug,
		http: &http.Client{
			Timeout: 20 * time.Second,
			// A redirect would send the login hash or a password to another URL.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
			Transport: &http.Transport{
				DialContext:           (&net.Dialer{Timeout: 5 * time.Second}).DialContext,
				TLSHandshakeTimeout:   5 * time.Second,
				ResponseHeaderTimeout: 15 * time.Second,
				DisableKeepAlives:     disableKeepAlive,
				// Same as the exporter: the controllers use self-signed certificates.
				TLSClientConfig: &tls.Config{InsecureSkipVerify: true},
			},
		},
	}
}

// meUser is one entry of "show users" in JSON format.
type meUser struct {
	Username string `json:"username"`
	Roles    string `json:"roles"`
	UserType string `json:"user-type"`
	WBI      string `json:"interface-access-WBI"`
	CLI      string `json:"interface-access-CLI"`
	FTP      string `json:"interface-access-FTP"`
	SMIS     string `json:"interface-access-SMIS"`
	SNMP     string `json:"interface-access-SNMP"`
}

// interfaces lists the interfaces that the user can access, for example "wbi,cli".
func (u meUser) interfaces() string {
	var names []string
	for _, i := range []struct{ name, value string }{
		{"wbi", u.WBI}, {"cli", u.CLI}, {"ftp", u.FTP}, {"smis", u.SMIS}, {"snmp", u.SNMP},
	} {
		if strings.TrimSpace(i.value) != "" {
			names = append(names, i.name)
		}
	}
	if len(names) == 0 {
		return "-"
	}
	return strings.Join(names, ",")
}

// login opens a session with the login hash, the SHA-256 of "user_password".
func (c *meClient) login(ctx context.Context, hash string) error {
	c.session = ""
	st, err := c.get(ctx, "login", "/login/"+hash, nil, hash)
	if err != nil {
		return err
	}
	if st.Response == "" {
		return errors.New("login: reply has no session key")
	}
	c.session = st.Response
	return nil
}

// logout closes the session. A failure only leaves the session to time out.
func (c *meClient) logout(ctx context.Context) {
	if c.session == "" {
		return
	}
	_, _ = c.get(ctx, "exit", "/exit", nil)
	c.session = ""
}

func (c *meClient) users(ctx context.Context) ([]meUser, error) {
	var reply struct {
		Users []meUser `json:"users"`
	}
	if _, err := c.get(ctx, "show users", "/show/users", &reply); err != nil {
		return nil, err
	}
	return reply.Users, nil
}

// createMonitorUser runs "create user interfaces wbi,cli password <p> roles monitor <name>".
func (c *meClient) createMonitorUser(ctx context.Context, name, password string) error {
	_, err := c.get(ctx, "create user",
		"/create/user/interfaces/wbi,cli/password/"+password+"/roles/monitor/"+name, nil, password)
	return err
}

// setPassword runs "set user password <p> <name>".
func (c *meClient) setPassword(ctx context.Context, name, password string) error {
	_, err := c.get(ctx, "set user", "/set/user/password/"+password+"/"+name, nil, password)
	return err
}

// get sends one command and checks its status block. label names the
// command in errors and debug lines. secrets are removed from controller
// messages. When out is not nil, get decodes the reply into it.
func (c *meClient) get(ctx context.Context, label, path string, out any, secrets ...string) (Me.Status, error) {
	var st Me.Status
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+path, nil)
	if err != nil {
		// The error text holds the URL.
		return st, fmt.Errorf("%s: cannot make the request", label)
	}
	req.Header.Set("dataType", "json")
	if c.session != "" {
		req.Header.Set("sessionKey", c.session)
	}
	start := time.Now()
	resp, err := c.http.Do(req)
	if err != nil {
		c.debugf(label, "error", start)
		return st, fmt.Errorf("%s: %s", label, transportError(err))
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	c.debugf(label, resp.Status, start)
	if err != nil {
		return st, fmt.Errorf("%s: read reply: %s", label, transportError(err))
	}
	if resp.StatusCode != http.StatusOK {
		return st, fmt.Errorf("%s: HTTP %d", label, resp.StatusCode)
	}
	var reply struct {
		Status []Me.Status `json:"status"`
	}
	if json.Unmarshal(body, &reply) != nil || len(reply.Status) == 0 {
		return st, fmt.Errorf("%s: reply has no status", label)
	}
	st = reply.Status[0]
	if st.ResponseTypeNumeric != 0 {
		return st, fmt.Errorf("%s: %s", label, redact(st.Response, secrets...))
	}
	if out != nil && json.Unmarshal(body, out) != nil {
		return st, fmt.Errorf("%s: cannot decode the reply", label)
	}
	return st, nil
}

func (c *meClient) debugf(label, status string, start time.Time) {
	if c.debug != nil {
		_, _ = fmt.Fprintf(c.debug, "debug: GET %s: %s (%s)\n", label, status, time.Since(start).Round(time.Millisecond))
	}
}

// transportError drops the URL that *url.Error puts in its text.
func transportError(err error) string {
	var uerr *url.Error
	if errors.As(err, &uerr) {
		if uerr.Timeout() {
			return "timeout"
		}
		return uerr.Err.Error()
	}
	return err.Error()
}

func redact(msg string, secrets ...string) string {
	for _, s := range secrets {
		if s != "" {
			msg = strings.ReplaceAll(msg, s, "<redacted>")
		}
	}
	return msg
}
