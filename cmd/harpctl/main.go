// harpctl is a small operations helper for a running HARP proxy.
package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	pb "github.com/SimonWaldherr/HARP/harp"
)

const defaultProxyHTTPAddr = "http://localhost:8080"

type exitCode int

const (
	exitOK exitCode = iota
	exitUsage
	exitFailure
)

func main() {
	os.Exit(int(run(os.Args[1:], os.Stdout, os.Stderr)))
}

func run(args []string, stdout, stderr io.Writer) exitCode {
	if len(args) == 0 {
		printUsage(stderr)
		return exitUsage
	}

	cmd := args[0]
	switch cmd {
	case "forget-service":
		return runAdminCommand(cmd, args[1:], stdout, stderr)
	case "status":
		return runStatus(args[1:], stdout, stderr)
	case "enrollment":
		return runEnrollment(args[1:], stdout, stderr)
	case "keygen", "identity":
		return runIdentity(cmd, args[1:], stdout, stderr)
	case "health", "ready", "live", "metrics":
		return runGet(cmd, args[1:], stdout, stderr)
	case "wait":
		return runWait(args[1:], stdout, stderr)
	case "help", "-h", "--help":
		printUsage(stdout)
		return exitOK
	default:
		fmt.Fprintf(stderr, "unknown command %q\n\n", cmd)
		printUsage(stderr)
		return exitUsage
	}
}

func runGet(cmd string, args []string, stdout, stderr io.Writer) exitCode {
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.SetOutput(stderr)
	addr := fs.String("addr", defaultProxyHTTPAddr, "HARP HTTP proxy base URL")
	timeout := fs.Duration("timeout", 5*time.Second, "HTTP request timeout")
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	if fs.NArg() != 0 {
		fmt.Fprintf(stderr, "%s does not accept positional arguments\n", cmd)
		return exitUsage
	}

	path := commandPath(cmd)
	body, statusCode, err := fetch(context.Background(), http.DefaultClient, *addr, path, *timeout)
	if err != nil {
		fmt.Fprintf(stderr, "%s failed: %v\n", cmd, err)
		return exitFailure
	}
	fmt.Fprintln(stdout, strings.TrimRight(string(body), "\n"))
	if statusCode < 200 || statusCode >= 300 {
		return exitFailure
	}
	return exitOK
}

func runWait(args []string, stdout, stderr io.Writer) exitCode {
	fs := flag.NewFlagSet("wait", flag.ContinueOnError)
	fs.SetOutput(stderr)
	addr := fs.String("addr", defaultProxyHTTPAddr, "HARP HTTP proxy base URL")
	timeout := fs.Duration("timeout", 30*time.Second, "maximum time to wait")
	interval := fs.Duration("interval", time.Second, "delay between readiness checks")
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(stderr, "wait does not accept positional arguments")
		return exitUsage
	}
	if *timeout <= 0 {
		fmt.Fprintln(stderr, "timeout must be positive")
		return exitUsage
	}
	if *interval <= 0 {
		fmt.Fprintln(stderr, "interval must be positive")
		return exitUsage
	}

	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()

	ticker := time.NewTicker(*interval)
	defer ticker.Stop()

	for {
		body, statusCode, err := fetch(ctx, http.DefaultClient, *addr, "/readyz", *interval)
		if err == nil && statusCode >= 200 && statusCode < 300 {
			fmt.Fprintln(stdout, strings.TrimRight(string(body), "\n"))
			return exitOK
		}

		select {
		case <-ctx.Done():
			fmt.Fprintf(stderr, "HARP did not become ready within %s\n", timeout.String())
			return exitFailure
		case <-ticker.C:
		}
	}
}

func fetch(ctx context.Context, client *http.Client, baseURL, path string, timeout time.Duration) ([]byte, int, error) {
	endpoint, err := joinURL(baseURL, path)
	if err != nil {
		return nil, 0, err
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, 0, err
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	return body, resp.StatusCode, nil
}

func joinURL(baseURL, path string) (string, error) {
	if strings.TrimSpace(baseURL) == "" {
		return "", errors.New("addr must not be empty")
	}
	if !strings.Contains(baseURL, "://") {
		baseURL = "http://" + baseURL
	}
	parsed, err := url.Parse(baseURL)
	if err != nil {
		return "", err
	}
	if parsed.Scheme == "" || parsed.Host == "" {
		return "", fmt.Errorf("invalid addr %q", baseURL)
	}
	parsed.Path = strings.TrimRight(parsed.Path, "/") + path
	parsed.RawQuery = ""
	parsed.Fragment = ""
	return parsed.String(), nil
}

func commandPath(cmd string) string {
	switch cmd {
	case "health":
		return "/healthz"
	case "ready":
		return "/readyz"
	case "live":
		return "/livez"
	case "metrics":
		return "/metrics"
	default:
		return "/healthz"
	}
}

func printUsage(w io.Writer) {
	fmt.Fprint(w, `Usage:
  harpctl health  [-addr http://localhost:8080]
  harpctl ready   [-addr http://localhost:8080]
  harpctl live    [-addr http://localhost:8080]
  harpctl metrics [-addr http://localhost:8080]
  harpctl wait    [-addr http://localhost:8080] [-timeout 30s] [-interval 1s]

Commands:
	forget-service Remove an offline service: -service-id svc-... [-addr URL].
	status   Fetch admin nodes/connections: -addr URL [-admin-path /admin].
	enrollment Generate a one-time token: -node-id stable-name [-ttl 1h].
	keygen   Create an Ed25519 identity: -out node.pem [-node-id stable-name].
	identity Show the public identity: -key node.pem [-node-id stable-name].
  health   Fetch /healthz.
  ready    Fetch /readyz.
  live     Fetch /livez.
  metrics  Fetch /metrics.
  wait     Poll /readyz until the proxy is ready or the timeout expires.
`)
}

func runStatus(args []string, stdout, stderr io.Writer) exitCode {
	return runAdminCommand("status", args, stdout, stderr)
}

func runAdminCommand(cmd string, args []string, stdout, stderr io.Writer) exitCode {
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.SetOutput(stderr)
	addr := fs.String("addr", defaultProxyHTTPAddr, "proxy base URL")
	admin := fs.String("admin-path", "/admin", "configured admin path")
	timeout := fs.Duration("timeout", 5*time.Second, "request timeout")
	user := fs.String("username", "admin", "admin user; password from HARP_ADMIN_PASSWORD")
	service := fs.String("service-id", "", "offline service ID to remove")
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	if fs.NArg() != 0 {
		return exitUsage
	}
	method, suffix := http.MethodGet, "/api/status"
	if cmd == "forget-service" {
		if *service == "" || strings.ContainsAny(*service, "/?#") {
			fmt.Fprintln(stderr, "a service-id is required")
			return exitUsage
		}
		method, suffix = http.MethodDelete, "/api/services/"+url.PathEscape(*service)
	}
	endpoint, err := joinURL(*addr, strings.TrimRight(*admin, "/")+suffix)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return exitFailure
	}
	ctx, cancel := context.WithTimeout(context.Background(), *timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, endpoint, nil)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return exitFailure
	}
	if password := os.Getenv("HARP_ADMIN_PASSWORD"); password != "" {
		req.SetBasicAuth(*user, password)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return exitFailure
	}
	defer resp.Body.Close()
	if _, err := io.Copy(stdout, io.LimitReader(resp.Body, 4<<20)); err != nil {
		fmt.Fprintln(stderr, err)
		return exitFailure
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return exitFailure
	}
	return exitOK
}

func runEnrollment(args []string, stdout, stderr io.Writer) exitCode {
	fs := flag.NewFlagSet("enrollment", flag.ContinueOnError)
	fs.SetOutput(stderr)
	id := fs.String("node-id", "", "required node ID")
	ttl := fs.Duration("ttl", time.Hour, "token validity")
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	if *id == "" || *ttl <= 0 || fs.NArg() != 0 {
		fmt.Fprintln(stderr, "node-id and a positive ttl are required")
		return exitUsage
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		fmt.Fprintln(stderr, err)
		return exitFailure
	}
	token := base64.RawURLEncoding.EncodeToString(raw)
	digest := sha256.Sum256([]byte(token))
	if err := json.NewEncoder(stdout).Encode(map[string]any{"token": token, "enrollment": map[string]any{"nodeId": *id, "tokenHash": hex.EncodeToString(digest[:]), "expiresAt": time.Now().UTC().Add(*ttl)}}); err != nil {
		fmt.Fprintln(stderr, err)
		return exitFailure
	}
	return exitOK
}

func runIdentity(cmd string, args []string, stdout, stderr io.Writer) exitCode {
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	fs.SetOutput(stderr)
	out := fs.String("out", "node.pem", "new private key file (never overwritten)")
	keyFile := fs.String("key", "node.pem", "existing private key file")
	nodeID := fs.String("node-id", "", "stable operator-assigned node ID (default: public key fingerprint)")
	if err := fs.Parse(args); err != nil {
		return exitUsage
	}
	if fs.NArg() != 0 {
		return exitUsage
	}
	var pub ed25519.PublicKey
	var err error
	if cmd == "keygen" {
		pub, err = pb.GenerateIdentity(*out)
	} else {
		var key ed25519.PrivateKey
		key, err = pb.LoadIdentity(*keyFile)
		if err == nil {
			pub = key.Public().(ed25519.PublicKey)
		}
	}
	if err != nil {
		fmt.Fprintln(stderr, err)
		return exitFailure
	}
	id := *nodeID
	if id == "" {
		id = pb.NodeID(pub)
	}
	if err := json.NewEncoder(stdout).Encode(map[string]any{"id": id, "publicKeys": []string{base64.StdEncoding.EncodeToString(pub)}, "state": "approved"}); err != nil {
		fmt.Fprintln(stderr, err)
		return exitFailure
	}
	return exitOK
}
