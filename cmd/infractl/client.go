package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type client struct {
	base  *url.URL
	token string
	http  *http.Client
}

type apiError struct {
	status  int
	message string
}

func (e *apiError) Error() string {
	return fmt.Sprintf("API %d: %s", e.status, e.message)
}

func newClient(rawURL, token string, allowHTTP bool) (*client, error) {
	u, err := url.Parse(rawURL)
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return nil, errors.New("URL must be an HTTPS origin without credentials, path, query, or fragment")
	}
	if u.Scheme != "https" {
		ip := net.ParseIP(u.Hostname())
		loopback := u.Hostname() == "localhost" || (ip != nil && ip.IsLoopback())
		if u.Scheme != "http" || !allowHTTP || !loopback {
			return nil, errors.New("HTTPS required; --allow-http permits HTTP only on a loopback development server")
		}
	}
	if strings.ContainsAny(token, " \t\r\n") {
		return nil, errors.New("invalid token file contents")
	}
	u.Path = ""
	return &client{base: u, token: token, http: &http.Client{
		Timeout: 45 * time.Second,
		CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
			return errors.New("API redirects are not followed")
		},
	}}, nil
}

func (c *client) request(ctx context.Context, method, path string, body any) (json.RawMessage, error) {
	var data io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		data = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base.String()+path, data)
	if err != nil {
		return nil, errors.New("could not construct API request")
	}
	req.Header.Set("Accept", "application/json")
	if c.token != "" {
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	res, err := c.http.Do(req)
	if err != nil {
		if setup := tlsSetupError(err, false); setup != nil {
			return nil, setup
		}
		return nil, fmt.Errorf("API request failed: %s", c.safe(err.Error()))
	}
	defer res.Body.Close()
	b, err := io.ReadAll(io.LimitReader(res.Body, 8<<20+1))
	if err != nil {
		return nil, errors.New("could not read API response")
	}
	if len(b) > 8<<20 {
		return nil, errors.New("API response exceeds 8 MiB")
	}
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		var failure struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(b, &failure)
		if failure.Error == "" {
			failure.Error = http.StatusText(res.StatusCode)
		}
		return nil, &apiError{status: res.StatusCode, message: c.safe(failure.Error)}
	}
	if len(bytes.TrimSpace(b)) == 0 {
		return json.RawMessage("null"), nil
	}
	if !json.Valid(b) {
		return nil, errors.New("API returned invalid JSON")
	}
	return json.RawMessage(b), nil
}

func (c *client) safe(s string) string {
	if c.token != "" {
		s = strings.ReplaceAll(s, c.token, "[REDACTED]")
	}
	return terminalText(s)
}

func terminalText(s string) string {
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' || (r >= 32 && r <= 126) {
			return r
		}
		return '?'
	}, s)
}

func defaultConfig() (string, error) {
	dir, err := clientConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "token"), nil
}

func readToken(path string) (string, error) {
	b, err := readPrivateFile(path, 64<<10)
	if err != nil {
		return "", err
	}
	token := strings.TrimSpace(string(b))
	if token == "" || strings.ContainsAny(token, " \t\r\n") {
		return "", errors.New("token file must contain one nonempty bearer token")
	}
	return token, nil
}

func readPrivateFile(path string, limit int64) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 {
		return nil, errors.New("private config file must be a regular, non-symlink file with mode 0600 or stricter")
	}
	if info.Size() > limit {
		return nil, errors.New("private config file is too large")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, errors.New("cannot read private config file")
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) || !opened.Mode().IsRegular() || opened.Mode().Perm()&0077 != 0 {
		return nil, errors.New("private config file changed while opening")
	}
	b, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || int64(len(b)) > limit {
		return nil, errors.New("cannot read private config file or file exceeds size limit")
	}
	return b, nil
}

func saveToken(path, token string) error {
	return savePrivateFile(path, []byte(token+"\n"))
}

func savePrivateFile(path string, contents []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return errors.New("cannot create protected config directory")
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 || info.Mode().Perm()&0077 != 0 {
		return errors.New("config directory must be a non-symlink directory with mode 0700")
	}
	// O_EXCL avoids following or overwriting an existing file.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return errors.New("cannot create private config file; remove the existing file explicitly before replacing it")
	}
	ok := false
	defer func() {
		_ = f.Close()
		if !ok {
			_ = os.Remove(path)
		}
	}()
	if _, err := f.Write(contents); err != nil {
		return errors.New("cannot save private config file")
	}
	if err := f.Sync(); err != nil {
		return errors.New("cannot sync private config file")
	}
	if err := f.Close(); err != nil {
		return errors.New("cannot close private config file")
	}
	ok = true
	return nil
}
