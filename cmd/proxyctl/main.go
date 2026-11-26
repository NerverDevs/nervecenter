// Command proxyctl manages the Amazon Quick proxy pool through the v8 API.
package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"os/signal"
	"strings"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/proxyutil"
)

const poolPath = "/v8/management/routing/amazonquick/proxy-pool"
const maxBody = 1 << 20

const usage = `Usage: proxyctl <command> [flags] [argument]

  import  <list.txt>          Add proxies from a text file
  list                      List the pool without secrets
  test                      Check connectivity to Amazon Quick
  apply   [--replace]       Assign verified proxies to existing accounts
  auto    [--replace] <list.txt>  Import, check and apply
  accounts                  List Amazon Quick account assignments
  settings <on|off>          Set automatic assignment for new accounts
  export  --out <file>       Save proxy URLs to a new private file

Each command accepts --url before its argument. The default is
CPA_MANAGEMENT_URL or http://127.0.0.1:8317. Set CPA_MANAGEMENT_KEY in the environment.
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintf(os.Stderr, "proxyctl: %v\n", err)
		os.Exit(1)
	}
}

type managementClient struct {
	base string
	key  string
	http *http.Client
}

func newManagementClient(raw, key string) (managementClient, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Hostname() == "" || u.User != nil || u.Opaque != "" || u.RawPath != "" || u.RawQuery != "" || u.ForceQuery || strings.Contains(raw, "#") ||
		(u.Path != "" && u.Path != "/") {
		return managementClient{}, errors.New("invalid management URL")
	}
	addr, _ := netip.ParseAddr(u.Hostname())
	loopback := addr.IsLoopback() || strings.EqualFold(u.Hostname(), "localhost")
	if u.Scheme != "https" && (u.Scheme != "http" || !loopback) {
		return managementClient{}, errors.New("use HTTPS for non-loopback management URLs")
	}
	if key = strings.TrimSpace(key); key == "" {
		return managementClient{}, errors.New("CPA_MANAGEMENT_KEY is not set")
	}
	return managementClient{base: strings.TrimRight(u.String(), "/"), key: key, http: &http.Client{
		Transport:     proxyutil.NewDirectTransport(),
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}, nil
}

func (m managementClient) request(ctx context.Context, method, path string, payload any) ([]byte, int, error) {
	var body []byte
	if payload != nil {
		var err error
		body, err = json.Marshal(payload)
		if err != nil {
			return nil, 0, errors.New("could not encode request")
		}
	}
	r, errRequest := http.NewRequestWithContext(ctx, method, m.base+poolPath+path, bytes.NewReader(body))
	if errRequest != nil {
		return nil, 0, errors.New("could not construct management request")
	}
	r.Header.Set("Authorization", "Bearer "+m.key)
	if payload != nil {
		r.Header.Set("Content-Type", "application/json")
	}
	resp, errDo := m.http.Do(r)
	if errDo != nil {
		if ctx.Err() != nil {
			return nil, 0, ctx.Err()
		}
		return nil, 0, errors.New("management request failed")
	}
	defer func() { _ = resp.Body.Close() }()
	raw, errRead := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if errRead != nil || len(raw) > maxBody {
		return nil, 0, errors.New("invalid management response body")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var result struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(raw, &result) == nil && result.Error != "" {
			return nil, resp.StatusCode, fmt.Errorf("management HTTP %d: %s", resp.StatusCode, result.Error)
		}
		return nil, resp.StatusCode, fmt.Errorf("management HTTP %d", resp.StatusCode)
	}
	return raw, resp.StatusCode, nil
}

func run(ctx context.Context, args []string, out, stderr io.Writer) error {
	if len(args) == 0 || args[0] == "help" || args[0] == "--help" {
		_, err := fmt.Fprint(out, usage)
		return err
	}
	cmd := args[0]
	switch cmd {
	case "import", "list", "test", "apply", "auto", "accounts", "settings", "export":
	default:
		return errors.New("unknown command; see proxyctl help")
	}
	base := strings.TrimSpace(os.Getenv("CPA_MANAGEMENT_URL"))
	if base == "" {
		base = "http://127.0.0.1:8317"
	}
	flags := flag.NewFlagSet(cmd, flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.Usage = func() { _, _ = fmt.Fprint(stderr, usage) }
	managementURL := flags.String("url", base, "CPA management server origin")
	var replace bool
	var exportPath string
	if cmd == "apply" || cmd == "auto" {
		flags.BoolVar(&replace, "replace", false, "replace existing account proxies")
	}
	if cmd == "export" {
		flags.StringVar(&exportPath, "out", "", "new private output file")
	}
	if err := flags.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	needsArg := cmd == "import" || cmd == "auto" || cmd == "settings"
	if (needsArg && flags.NArg() != 1) || (!needsArg && flags.NArg() != 0) || (cmd == "export" && exportPath == "") {
		return errors.New("invalid arguments; see proxyctl help")
	}
	client, errClient := newManagementClient(*managementURL, os.Getenv("CPA_MANAGEMENT_KEY"))
	if errClient != nil {
		return errClient
	}
	defer client.http.CloseIdleConnections()
	call := func(method, path string, payload any) error {
		body, status, err := client.request(ctx, method, path, payload)
		if err != nil {
			return err
		}
		if _, errPrint := fmt.Fprintln(out, string(body)); errPrint != nil {
			return errPrint
		}
		if status == http.StatusMultiStatus {
			return errors.New("some proxy assignments failed")
		}
		return nil
	}
	switch cmd {
	case "import", "auto":
		data, errRead := readProxyList(flags.Arg(0))
		if errRead != nil {
			return errRead
		}
		if errImport := call(http.MethodPost, "/import", map[string]string{"text": string(data)}); errImport != nil || cmd == "import" {
			return errImport
		}
		if errTest := call(http.MethodPost, "/test", nil); errTest != nil {
			return errTest
		}
		return call(http.MethodPost, "/apply", map[string]bool{"all": true, "replace": replace})
	case "test":
		return call(http.MethodPost, "/test", nil)
	case "apply":
		return call(http.MethodPost, "/apply", map[string]bool{"all": true, "replace": replace})
	case "accounts":
		return call(http.MethodGet, "/accounts", nil)
	case "settings":
		switch value := flags.Arg(0); value {
		case "on", "off":
			return call(http.MethodPatch, "/settings", map[string]bool{"auto_assign": value == "on"})
		default:
			return errors.New("settings requires on or off")
		}
	case "export":
		body, _, errExport := client.request(ctx, http.MethodGet, "/export", nil)
		if errExport != nil {
			return errExport
		}
		return writeExport(exportPath, body)
	default:
		return call(http.MethodGet, "", nil)
	}
}

func readProxyList(path string) ([]byte, error) {
	bad := errors.New("proxy list must be a readable regular file up to 1 MiB")
	info, errInfo := os.Stat(path)
	if errInfo != nil || !info.Mode().IsRegular() || info.Size() > maxBody {
		return nil, bad
	}
	f, errOpen := os.Open(path)
	if errOpen != nil {
		return nil, bad
	}
	body, errRead := io.ReadAll(io.LimitReader(f, maxBody+1))
	errClose := f.Close()
	if errRead != nil || errClose != nil || len(body) > maxBody {
		return nil, bad
	}
	return body, nil
}

func writeExport(path string, body []byte) error {
	f, errOpen := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errOpen != nil {
		return errors.New("could not create a new export file; the destination must not exist")
	}
	_, errWrite := f.Write(body)
	errClose := f.Close()
	if errWrite != nil || errClose != nil {
		_ = os.Remove(path)
		return errors.New("could not write the proxy export")
	}
	return nil
}
