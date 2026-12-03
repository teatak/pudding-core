package codexruntime

import (
	"crypto/rand"
	"crypto/subtle"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

const TokenCommand = "codex-access-token"
const tokenEnv = "PUDDING_CODEX_AUTH"
const tokenCommandTimeout = time.Minute

// Only the app-server's credential helper receives this per-process capability.
// The refresh token stays in the daemon's account service.
func serveAccessToken(token func() (string, error)) (*http.Server, string, error) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, "", err
	}
	secret := rand.Text()
	mux := http.NewServeMux()
	mux.HandleFunc("POST /token", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+secret)) != 1 {
			http.Error(w, "invalid Codex turn credential", http.StatusForbidden)
			return
		}
		access, err := token()
		if err != nil {
			http.Error(w, err.Error(), http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "text/plain")
		io.WriteString(w, access)
	})
	server := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second, WriteTimeout: tokenCommandTimeout, IdleTimeout: 5 * time.Second}
	go server.Serve(ln)
	return server, strconv.Itoa(ln.Addr().(*net.TCPAddr).Port) + ":" + secret, nil
}

// WriteAccessToken implements the Codex auth.command contract. Its only output
// on success is the access token, on the private stdout pipe back to Codex.
func WriteAccessToken(out io.Writer) error {
	port, secret, ok := strings.Cut(os.Getenv(tokenEnv), ":")
	n, err := strconv.ParseUint(port, 10, 16)
	if !ok || err != nil || n == 0 || secret == "" {
		return errors.New("no active Pudding Codex turn credential")
	}
	req, err := http.NewRequest(http.MethodPost, "http://127.0.0.1:"+port+"/token", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+secret)
	client := &http.Client{Timeout: tokenCommandTimeout, Transport: &http.Transport{Proxy: nil, DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		reason, err := io.ReadAll(io.LimitReader(res.Body, 1024))
		if err != nil {
			return err
		}
		return fmt.Errorf("Pudding Codex credential (%d): %s", res.StatusCode, strings.TrimSpace(string(reason)))
	}
	_, err = io.Copy(out, res.Body)
	return err
}
