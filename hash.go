package main

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"golang.org/x/term"
)

// loginHash is the value for GET /api/login/<hash>: SHA-256 of "user_password".
func loginHash(user, password string) string {
	sum := sha256.Sum256([]byte(user + "_" + password))
	return hex.EncodeToString(sum[:])
}

// runHash asks for the login of one controller and prints an auth.yaml entry.
// Prompts go to stderr, so `me_exporter hash >> auth.yaml` works.
func runHash(args []string, stdin *os.File, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("hash", flag.ContinueOnError)
	fs.SetOutput(stderr)
	instance := fs.String("instance", "", "Controller address, as Prometheus sends it in ?target=.")
	url := fs.String("url", "", "API URL. Default: https://<instance>/api.")
	user := fs.String("user", "", "Controller user name.")
	if err := fs.Parse(args); err != nil {
		return err
	}

	in := bufio.NewReader(stdin)
	ask := func(prompt string, v *string) error {
		if *v != "" {
			return nil
		}
		_, _ = fmt.Fprint(stderr, prompt)
		line, err := in.ReadString('\n')
		*v = strings.TrimSpace(line)
		if *v == "" {
			return fmt.Errorf("%s is empty: %v", strings.TrimSuffix(prompt, ": "), err)
		}
		return nil
	}
	if err := ask("Instance: ", instance); err != nil {
		return err
	}
	if *url == "" {
		*url = "https://" + *instance + "/api"
	}
	if err := ask("User: ", user); err != nil {
		return err
	}

	password, err := readPassword(in, stdin, stderr)
	if err != nil {
		return err
	}

	_, err = fmt.Fprintf(stdout, "  - instance: %s\n    url: %s\n    hash: %s\n",
		*instance, *url, loginHash(*user, password))
	return err
}

// readPassword does not echo the password on a terminal and asks for it two
// times. Without a terminal it reads one line, for scripts and tests.
func readPassword(in *bufio.Reader, stdin *os.File, stderr io.Writer) (string, error) {
	fd := int(stdin.Fd())
	if !term.IsTerminal(fd) {
		line, err := in.ReadString('\n')
		p := strings.TrimRight(line, "\r\n")
		if p == "" {
			return "", fmt.Errorf("password is empty: %v", err)
		}
		return p, nil
	}

	read := func(prompt string) (string, error) {
		_, _ = fmt.Fprint(stderr, prompt)
		b, err := term.ReadPassword(fd)
		_, _ = fmt.Fprintln(stderr)
		return string(b), err
	}
	p, err := read("Password: ")
	if err != nil {
		return "", err
	}
	if p == "" {
		return "", errors.New("password is empty")
	}
	again, err := read("Password again: ")
	if err != nil {
		return "", err
	}
	if p != again {
		return "", errors.New("passwords do not match")
	}
	return p, nil
}
