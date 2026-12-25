package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	artemis "github.com/Christopher-Schulze/Artemis"
	"github.com/Christopher-Schulze/Artemis/diagnostics"
	"github.com/Christopher-Schulze/Artemis/profile"
)

const (
	credentialStoreName = "credentials.enc"
	maxPasswordLine     = 4096
)

// openCredentialStore opens the credential store below root. An empty keyFile uses
// the secret store of the operating system and nothing else.
func openCredentialStore(ctx context.Context, root, keyFile string) (*profile.CredentialStore, error) {
	if strings.TrimSpace(root) == "" {
		return nil, errors.New("credentials need a profile root")
	}
	source, err := profile.PlatformKeySource()
	if keyFile != "" {
		source, err = profile.FileKeySource(keyFile), nil
	}
	if err != nil {
		return nil, err
	}
	store, health, err := profile.OpenCredentialStore(ctx, filepath.Join(root, credentialStoreName), source)
	if err != nil {
		return nil, err
	}
	if health.Degraded {
		slog.Warn("browser credentials are only as safe as their key file", "source", health.Source, "reason", health.Reason)
	}
	return store, nil
}

// credentialTrace writes every decision to use a credential to the audit file of the
// server.
func credentialTrace(config diagnostics.Config) (artemis.CredentialTrace, error) {
	store, err := diagnostics.NewStore(config)
	if err != nil {
		return nil, err
	}
	return func(lease *profile.BrowserSessionLease, decision error) error {
		record := diagnostics.PolicyDecision{
			Operation: "browser_session_authority", Transport: "cdp", Host: strings.ToLower(lease.Scope.Domain),
			Result: "allow", ReasonCode: lease.Scope.OperationClass, SessionRef: store.SessionRef(lease.ID),
		}
		if decision != nil {
			record.Result, record.ReasonCode = "deny", "credential_refused"
			if errors.Is(decision, profile.ErrSessionLease) {
				record.ReasonCode = "session_lease_invalid"
			}
		}
		return store.AppendPolicy(record)
	}, nil
}

func cmdCredentials(args []string) int {
	return runCredentials(args, os.Stdin, os.Stdout)
}

func runCredentials(args []string, stdin io.Reader, stdout *os.File) int {
	fs := newFlagSet("credentials")
	root := fs.String("root", "", "profile root of the server that uses the credentials")
	op := fs.String("op", "list", "list, add, delete")
	name := fs.String("profile", "", "profile that may use the credential")
	domain := fs.String("domain", "", "domain of the login page")
	username := fs.String("username", "", "user name for add")
	successCheck := fs.String("success-check", "", "for add: CSS selector that only the logged-in page shows")
	id := fs.String("id", "", "credential ID for delete")
	keyFile := fs.String("dev-key-file", "", "development only: keep the master key in this private file instead of the system secret store")
	fs.Usage = func() {
		fmt.Fprintf(os.Stderr, `usage: artemis credentials --root DIR [flags]

add reads the password as one line from standard input.

Flags:
`)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if fs.NArg() != 0 || *root == "" {
		errf("credentials: --root required; positional arguments are not accepted")
		return 2
	}
	switch *op {
	case "list":
	case "add":
		if *name == "" || *domain == "" || *username == "" {
			errf("credentials: --profile, --domain and --username required for add")
			return 2
		}
	case "delete":
		if *id == "" {
			errf("credentials: --id required for delete")
			return 2
		}
	default:
		errf("credentials: unsupported operation %q", *op)
		return 2
	}
	ctx, cancel := signalContext()
	defer cancel()
	store, err := openCredentialStore(ctx, *root, *keyFile)
	if err != nil {
		errf("credentials: %v", err)
		return 1
	}
	var value any
	switch *op {
	case "list":
		value, err = store.ListCredentials(*name)
	case "add":
		line, readErr := bufio.NewReader(io.LimitReader(stdin, maxPasswordLine+1)).ReadString('\n')
		password := strings.TrimRight(line, "\r\n")
		if len(line) > maxPasswordLine {
			errf("credentials: the password is longer than %d bytes", maxPasswordLine)
			return 2
		}
		if (readErr != nil && !errors.Is(readErr, io.EOF)) || password == "" {
			errf("credentials: standard input holds no password")
			return 2
		}
		var stored string
		stored, err = store.StoreCredential(*name, *domain, *username, password, profile.LoginSelectors{SuccessCheck: *successCheck})
		value = map[string]string{"id": stored}
	case "delete":
		err = store.DeleteCredential(*id)
		value = map[string]string{"status": "deleted", "id": *id}
	}
	if err == nil {
		err = printJSON(stdout, value)
	}
	if err != nil {
		errf("credentials: %v", err)
		return 1
	}
	return 0
}
