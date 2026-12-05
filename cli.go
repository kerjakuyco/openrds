package main

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"sort"
	"strings"
	"time"
)

const helpText = `OpenRDS database control plane

Run without arguments to start the server. On the VPS, from the installation
directory:

  docker compose exec openrds openrds reset-password <username>
      Print a one-time link that lets the account choose a new password,
      for example when the only administrator has forgotten theirs.

  docker compose exec openrds openrds reset-two-factor <username>
      Turn off two-factor sign-in for an account that lost its phone and
      its recovery codes. It signs in with its password, then sets it up
      again.

  docker compose exec openrds openrds setup-code
      Print the code the first page asks for when the console is open to
      the internet, until the administrator account exists.

  docker compose exec openrds openrds api-key
      Print the API key that scripts send as "Authorization: Bearer <key>".

  docker compose exec openrds openrds rotate-api-key
      Replace the API key, for example after it leaked, and print the new
      one. The old key stops working at once.

  docker compose exec openrds openrds version
      Print the commit this OpenRDS was built from.
`

// command runs a maintenance command and returns the process exit code.
func command(args []string, out, errOut io.Writer) int {
	dir := env("OPENRDS_DATA_DIR", ".openrds")
	switch args[0] {
	case "reset-password":
		if len(args) != 2 {
			fmt.Fprintln(errOut, "Usage: openrds reset-password <username>")
			return 2
		}
		key, err := adminToken(dir)
		if err == nil {
			var link string
			if link, err = resetPassword(localURL(), key, args[1], publicURL()); err == nil {
				fmt.Fprintf(out, "Send this one-time link to %s. It works once and expires in 72 hours:\n\n  %s\n", args[1], link)
				if _, public := publicSite(); !public {
					fmt.Fprintln(out, "\nIf you are not on the VPS, open it through an SSH tunnel to the dashboard port.")
				}
				return 0
			}
		}
		fmt.Fprintln(errOut, err)
		return 1
	case "reset-two-factor":
		if len(args) != 2 {
			fmt.Fprintln(errOut, "Usage: openrds reset-two-factor <username>")
			return 2
		}
		key, err := adminToken(dir)
		if err == nil {
			if err = resetTwoFactor(localURL(), key, args[1]); err == nil {
				fmt.Fprintf(out, "Two-factor sign-in is off for %s. They sign in with their password and set it up again from their account page.\n", args[1])
				return 0
			}
		}
		fmt.Fprintln(errOut, err)
		return 1
	case "setup-code":
		data, err := os.ReadFile(setupCodePath(dir))
		if errors.Is(err, os.ErrNotExist) {
			fmt.Fprintln(errOut, "There is no setup code: the administrator account exists, or the console opens only on this server, where it isn't needed.")
			return 1
		}
		if err != nil {
			fmt.Fprintln(errOut, err)
			return 1
		}
		fmt.Fprintln(out, strings.TrimSpace(string(data)))
		return 0
	case "api-key":
		key, err := adminToken(dir)
		if err != nil {
			fmt.Fprintln(errOut, err)
			return 1
		}
		fmt.Fprintln(out, key)
		return 0
	case "rotate-api-key":
		key, err := adminToken(dir)
		if err == nil {
			if key, err = rotateAPIKey(localURL(), key); err == nil {
				fmt.Fprintf(out, "The API key is replaced; the old one no longer works. Give scripts that use it the new key:\n\n  %s\n", key)
				return 0
			}
		}
		fmt.Fprintln(errOut, err)
		return 1
	case "gateway":
		return runGateway(out, errOut)
	case "update-run": // started by the console for an update from the dashboard
		return runUpdate(errOut)
	case "version":
		fmt.Fprintln(out, cmp.Or(revision, "unknown: built without OPENRDS_REVISION"))
		return 0
	case "help", "-h", "--help":
		fmt.Fprint(out, helpText)
		return 0
	default:
		fmt.Fprintf(errOut, "Unknown command %q.\n\n%s", args[0], helpText)
		return 2
	}
}

func listenPort() string {
	if _, port, err := net.SplitHostPort(env("OPENRDS_LISTEN", "127.0.0.1:8080")); err == nil && port != "" {
		return port
	}
	return "8080"
}

// The server inside the container, and the address people open in a browser.
func localURL() string { return "http://127.0.0.1:" + listenPort() }
func publicURL() string {
	return env("OPENRDS_PUBLIC_URL", "http://127.0.0.1:"+env("OPENRDS_PUBLIC_PORT", listenPort()))
}

// The running server's API, with the API key, so its accounts stay the single
// source of truth while it runs.
func cliCall(base, key string) func(method, path string, dst any) error {
	client := &http.Client{Timeout: 30 * time.Second}
	return func(method, path string, dst any) error {
		req, err := http.NewRequest(method, base+"/api/"+path, nil)
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("X-OpenRDS-Client", "command-line")
		resp, err := client.Do(req)
		if err != nil {
			return fmt.Errorf("cannot reach the OpenRDS server at %s; is it running? (%v)", base, err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if resp.StatusCode >= 300 {
			var e struct {
				Error string `json:"error"`
			}
			if json.Unmarshal(body, &e) != nil || e.Error == "" {
				e.Error = resp.Status
			}
			return errors.New(e.Error)
		}
		if dst == nil {
			return nil
		}
		return json.Unmarshal(body, dst)
	}
}

// The account with a username, through the API.
func cliAccount(call func(method, path string, dst any) error, username string) (userView, error) {
	var users []userView
	if err := call("GET", "users", &users); err != nil {
		return userView{}, err
	}
	if len(users) == 0 {
		return userView{}, errors.New("there are no accounts yet; open the dashboard and create the administrator account")
	}
	wanted := strings.ToLower(strings.TrimSpace(username))
	var names []string
	for _, u := range users {
		if u.Username == wanted {
			return u, nil
		}
		names = append(names, u.Username)
	}
	sort.Strings(names)
	return userView{}, fmt.Errorf("no account is called %q; the accounts are %s", username, strings.Join(names, ", "))
}

// resetPassword asks the running server for a reset link.
func resetPassword(base, key, username, public string) (string, error) {
	call := cliCall(base, key)
	u, err := cliAccount(call, username)
	if err != nil {
		return "", err
	}
	var res struct {
		Secret string `json:"secret"`
	}
	if err := call("POST", "users/"+u.ID+"/reset", &res); err != nil {
		return "", err
	}
	// On a public console, the address people open now: the domain once it
	// has its certificate.
	var site struct {
		Public bool   `json:"public"`
		URL    string `json:"url"`
	}
	if call("GET", "site", &site) == nil && site.Public && site.URL != "" {
		public = site.URL
	}
	return strings.TrimRight(public, "/") + "/#/invite/" + res.Secret, nil
}

// resetTwoFactor turns off an account's two-factor sign-in.
func resetTwoFactor(base, key, username string) error {
	call := cliCall(base, key)
	u, err := cliAccount(call, username)
	if err != nil {
		return err
	}
	if !u.TwoFactor {
		return fmt.Errorf("%s doesn’t use two-factor sign-in", u.Username)
	}
	return call("DELETE", "users/"+u.ID+"/two-factor", nil)
}

// rotateAPIKey asks the running server for a new API key: it writes the key
// file and stops the old key at once.
func rotateAPIKey(base, key string) (string, error) {
	var res struct {
		Key string `json:"key"`
	}
	if err := cliCall(base, key)("POST", "api-key/rotate", &res); err != nil {
		return "", err
	}
	return res.Key, nil
}
