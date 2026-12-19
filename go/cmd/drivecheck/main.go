//go:build livedrive

// Command drivecheck runs the live Google Drive checks V1–V7 that the multi-client
// sync design depends on (dev-docs/sync-engine-design.md §0, "Assumptions to Verify
// by Live Test") and prints one verdict per assumption.
//
// It is a developer tool, never part of the plugin: every file carries the
// `livedrive` build tag, so `go build ./go/...`, `go test ./go/...` and the Wasm
// build skip it. Run it against a dedicated test Google account:
//
//	VAULTSHARE_REFRESH_TOKEN=... go run -tags livedrive ./go/cmd/drivecheck
//
// Authentication uses the plugin's own gdrive.TokenManager and OAuth relay, so the
// checks run under the same app credential as the plugin (appProperties and the
// drive.file scope are both per-app). Drive calls are made with a small REST helper
// instead of gdrive.Client, because the features under test (appProperties stamps,
// keepRevisionForever, an interrupted resumable session) are not in that client yet.
//
// All work happens inside a new scratch folder named "VaultShare-drivecheck-<time>"
// in the account's My Drive. The folder is trashed at the end unless -keep is given.
// The V6 check permanently deletes one file it created itself.
//
// TODO(drivecheck-review): nine review findings are open, deferred to revisit much
// later; see REVIEW-2026-12-02.md in this directory.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"vaultshare/go/gdrive"
)

const (
	envRefreshToken = "VAULTSHARE_REFRESH_TOKEN"
	envRelayURL     = "VAULTSHARE_RELAY_URL"
	overallTimeout  = 15 * time.Minute
)

// Verdicts printed for each assumption.
const (
	verdictConfirmed    = "CONFIRMED"
	verdictContradicted = "CONTRADICTED"
	verdictInconclusive = "INCONCLUSIVE"
	verdictError        = "ERROR"
)

// result is the outcome of one assumption check.
type result struct {
	id      string
	title   string
	verdict string
	notes   []string
}

func (r *result) note(format string, args ...any) {
	r.notes = append(r.notes, fmt.Sprintf(format, args...))
}

// decide sets the verdict from a pass/fail observation, never upgrading a failure.
func (r *result) decide(ok bool) {
	switch {
	case !ok:
		r.verdict = verdictContradicted
	case r.verdict == "":
		r.verdict = verdictConfirmed
	}
}

// env is what every check works with: the REST helper and the scratch folder.
type env struct {
	a    *api
	root string
}

type check struct {
	id    string
	title string
	run   func(ctx context.Context, e *env, r *result) error
}

var checks = []check{
	{"V1", "A recent revision that is neither head nor Keep Forever can be downloaded", checkV1},
	{"V2", "Content or trash plus appProperties in one request apply together", checkV2},
	{"V3", "Metadata edits keep headRevisionId", checkV3},
	{"V4", "The change feed skips nothing under concurrent writes", checkV4},
	{"V5", "An interrupted resumable update leaves the head unchanged", checkV5},
	{"V6", "A trash appears in the feed as file.trashed=true, not removed", checkV6},
	{"V7", "Folder appProperties support presence heartbeats, feed delivery, merge, and limits", checkV7},
}

// memorySecrets satisfies gdrive.SecretPort for a token taken from the environment
// or a file. A rotated token is written back to the file when one was given;
// otherwise the rotation is only reported, because the tool has nowhere to keep it.
type memorySecrets struct {
	token   string
	file    string
	rotated bool
}

func (m *memorySecrets) LoadRefreshToken(context.Context) (string, error) { return m.token, nil }

func (m *memorySecrets) SaveRefreshToken(_ context.Context, token string) error {
	m.token = token
	m.rotated = true
	if m.file == "" {
		return nil
	}
	return os.WriteFile(m.file, []byte(token+"\n"), 0o600)
}

func main() {
	only := flag.String("only", "", "comma-separated checks to run, e.g. V1,V4 (default: all)")
	keep := flag.Bool("keep", false, "leave the scratch folder in place instead of trashing it")
	tokenFile := flag.String("token-file", "", "read the refresh token from this file instead of $"+envRefreshToken+
		"; a rotated token is written back to it")
	flag.Parse()

	if err := run(*only, *keep, *tokenFile); err != nil {
		fmt.Fprintln(os.Stderr, "drivecheck:", err)
		os.Exit(1)
	}
}

func run(only string, keep bool, tokenFile string) error {
	ctx, cancel := context.WithTimeout(context.Background(), overallTimeout)
	defer cancel()

	secrets := &memorySecrets{token: strings.TrimSpace(os.Getenv(envRefreshToken)), file: tokenFile}
	if tokenFile != "" {
		raw, err := os.ReadFile(tokenFile)
		if err != nil {
			return fmt.Errorf("read token file: %w", err)
		}
		secrets.token = strings.TrimSpace(string(raw))
	}
	if secrets.token == "" {
		return errors.New("no refresh token: set $" + envRefreshToken + " or pass -token-file")
	}

	hc := &http.Client{Timeout: 2 * time.Minute}
	tm := gdrive.NewTokenManager(hc, secrets, os.Getenv(envRelayURL))
	if _, err := tm.LoadFromSecrets(ctx); err != nil {
		return err
	}
	a := &api{hc: hc, tm: tm}

	email, err := a.accountEmail(ctx)
	if err != nil {
		return fmt.Errorf("log in: %w", err)
	}
	name := "VaultShare-drivecheck-" + time.Now().UTC().Format("20060102-150405")
	root, err := a.createFolder(ctx, "root", name)
	if err != nil {
		return fmt.Errorf("create scratch folder: %w", err)
	}
	fmt.Printf("# Drive live check, %s\n\nAccount: %s\nScratch folder: %s (%s)\n\n",
		time.Now().UTC().Format(time.RFC3339), email, name, root.ID)
	if !keep {
		defer func() {
			// A fresh context: the main one may have expired, and cleanup should still run.
			cctx, ccancel := context.WithTimeout(context.Background(), time.Minute)
			defer ccancel()
			if _, err := a.patchMeta(cctx, root.ID, map[string]any{"trashed": true}, nil); err != nil {
				fmt.Fprintln(os.Stderr, "drivecheck: could not trash the scratch folder:", err)
			}
		}()
	}

	wanted := strings.Split(strings.ToUpper(only), ",")
	e := &env{a: a, root: root.ID}
	failed := false
	for _, c := range checks {
		if only != "" && !slices.Contains(wanted, c.id) {
			continue
		}
		fmt.Fprintf(os.Stderr, "running %s...\n", c.id)
		r := &result{id: c.id, title: c.title}
		if err := c.run(ctx, e, r); err != nil {
			r.verdict = verdictError
			r.note("stopped: %v", err)
		}
		if r.verdict == "" {
			r.verdict = verdictInconclusive
		}
		failed = failed || r.verdict == verdictError
		fmt.Printf("## %s: %s\n\n**%s**\n\n", r.id, r.title, r.verdict)
		for _, n := range r.notes {
			fmt.Printf("- %s\n", n)
		}
		fmt.Println()
	}

	if secrets.rotated && tokenFile == "" {
		fmt.Fprintln(os.Stderr, "drivecheck: warning: the relay issued a new refresh token and it was not saved; "+
			"if the old one stops working, log in again and use -token-file next time")
	}
	if failed {
		return errors.New("at least one check could not run to completion")
	}
	return nil
}
