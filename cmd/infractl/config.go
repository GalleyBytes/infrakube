package main

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

type clientSettings struct {
	URL                        string `json:"url"`
	Issuer                     string `json:"issuer,omitempty"`
	ClientID                   string `json:"clientId,omitempty"`
	CertificateAuthority       []byte `json:"certificateAuthorityData,omitempty"`
	IssuerCertificateAuthority []byte `json:"issuerCertificateAuthorityData,omitempty"`
	AllowHTTP                  bool   `json:"allowHTTP,omitempty"`
}

func clientConfigDir() (string, error) {
	var dir string
	if runtime.GOOS == "windows" {
		var err error
		dir, err = os.UserConfigDir()
		if err != nil {
			return "", errors.New("cannot locate config directory; set --client-config and --config")
		}
	} else {
		dir = os.Getenv("XDG_CONFIG_HOME")
		if dir == "" {
			home, err := os.UserHomeDir()
			if err != nil {
				return "", errors.New("cannot locate home directory; set XDG_CONFIG_HOME or --client-config and --config")
			}
			dir = filepath.Join(home, ".config")
		}
	}
	if !filepath.IsAbs(dir) {
		return "", errors.New("config directory must be absolute; check XDG_CONFIG_HOME and the user home directory")
	}
	return filepath.Join(dir, "infrakube"), nil
}

func clientConfigPath() (string, error) {
	dir, err := clientConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "config.json"), nil
}

func loadClientOptions(o options, configuring bool) (options, error) {
	explicit := o.clientConfig != ""
	if !explicit {
		var err error
		o.clientConfig, err = clientConfigPath()
		if err != nil {
			return o, err
		}
	}
	var settings clientSettings
	raw, err := readPrivateFile(o.clientConfig, 1<<20)
	if err != nil && (!os.IsNotExist(err) || explicit && !configuring) {
		return o, fmt.Errorf("cannot read client settings: %w", err)
	}
	if err == nil {
		decoder := json.NewDecoder(bytes.NewReader(raw))
		decoder.DisallowUnknownFields()
		if err := decoder.Decode(&settings); err != nil {
			return o, errors.New("invalid client settings JSON; see infractl help")
		}
		if decoder.Decode(new(any)) != io.EOF {
			return o, errors.New("client settings must contain one JSON object")
		}
		if settings.URL == "" {
			return o, errors.New("client settings must include a platform url")
		}
	}
	if o.url == "" {
		o.url = settings.URL
	}
	if o.url == "" {
		o.url = "https://localhost:8443"
	}
	o.issuer, o.clientID = settings.Issuer, settings.ClientID
	o.allowHTTP = o.allowHTTP || settings.AllowHTTP
	o.caData, o.issuerCAData = settings.CertificateAuthority, settings.IssuerCertificateAuthority
	for _, entry := range []struct {
		file string
		data *[]byte
	}{
		{o.caFile, &o.caData}, {o.issuerCAFile, &o.issuerCAData},
	} {
		if entry.file != "" {
			file, err := os.Open(entry.file)
			if err != nil {
				return o, errors.New("cannot read certificate authority file")
			}
			info, err := file.Stat()
			if err != nil || !info.Mode().IsRegular() {
				file.Close()
				return o, errors.New("certificate authority file must be a regular file")
			}
			raw, err := io.ReadAll(io.LimitReader(file, 128<<10+1))
			closeErr := file.Close()
			if err != nil || closeErr != nil {
				return o, errors.New("cannot read certificate authority file")
			}
			*entry.data = raw
		}
		if len(*entry.data) > 0 {
			if _, err := caCertificates(*entry.data); err != nil {
				return o, err
			}
		} else if entry.file != "" {
			return o, errors.New("certificate authority file is empty")
		}
	}
	return o, nil
}

func caCertificates(data []byte) ([]*x509.Certificate, error) {
	if len(data) > 128<<10 {
		return nil, errors.New("certificate authority bundle exceeds 128 KiB")
	}
	var certificates []*x509.Certificate
	for len(bytes.TrimSpace(data)) > 0 {
		data = bytes.TrimSpace(data)
		if !bytes.HasPrefix(data, []byte("-----BEGIN CERTIFICATE-----")) {
			return nil, errors.New("certificate authority bundle must contain only PEM certificates, never private keys")
		}
		block, rest := pem.Decode(data)
		if block == nil || block.Type != "CERTIFICATE" || len(block.Headers) != 0 {
			return nil, errors.New("invalid certificate authority PEM")
		}
		cert, err := x509.ParseCertificate(block.Bytes)
		if err != nil || !cert.IsCA || !cert.BasicConstraintsValid || cert.KeyUsage != 0 && cert.KeyUsage&x509.KeyUsageCertSign == 0 {
			return nil, errors.New("certificate authority bundle must contain CA certificates that permit certificate signing")
		}
		certificates = append(certificates, cert)
		data = rest
	}
	if len(certificates) == 0 {
		return nil, errors.New("certificate authority bundle contains no certificates")
	}
	return certificates, nil
}

func (c *client) trustCA(data []byte) error {
	if len(data) == 0 {
		return nil
	}
	certificates, err := caCertificates(data)
	if err != nil {
		return err
	}
	roots, err := x509.SystemCertPool()
	if err != nil {
		return errors.New("cannot load operating system certificate authorities")
	}
	for _, cert := range certificates {
		roots.AddCert(cert)
	}
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return errors.New("cannot configure the HTTP TLS transport")
	}
	transport := base.Clone()
	transport.TLSClientConfig = &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	c.http.Transport = transport
	return nil
}

func configure(o options, args []string, out io.Writer) error {
	issuer, clientID := loginDefaults(o)
	pos, err := parseFlags("configure", args, func(f *flag.FlagSet) {
		f.StringVar(&issuer, "issuer", issuer, "")
		f.StringVar(&clientID, "client-id", clientID, "")
	})
	if err != nil || len(pos) != 0 {
		return errors.New("configure accepts --url ORIGIN, --issuer URL, --client-id ID, --certificate-authority FILE, and --issuer-certificate-authority FILE")
	}
	if strings.TrimSpace(clientID) == "" || strings.ContainsAny(clientID, " \r\n\t") {
		return errors.New("a nonempty OIDC client ID without whitespace is required")
	}
	if _, err := newClient(o.url, "", o.allowHTTP); err != nil {
		return err
	}
	if issuer != "" {
		if _, _, err := issuerClient(issuer, o.allowHTTP, o.issuerCAData); err != nil {
			return err
		}
	}
	settings := clientSettings{
		URL: o.url, Issuer: issuer, ClientID: clientID, AllowHTTP: o.allowHTTP,
		CertificateAuthority: o.caData, IssuerCertificateAuthority: o.issuerCAData,
	}
	raw, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return errors.New("cannot encode client settings")
	}
	if err := savePrivateFile(o.clientConfig, append(raw, '\n')); err != nil {
		return err
	}
	message := "Client settings saved. Run infractl login --open. TLS certificate and hostname verification remain enabled; browser/OS trust is unchanged."
	if issuer == "" {
		message = "Client settings saved. CLI device login still needs --issuer URL; obtain it from your administrator. Browser/OS trust is unchanged."
	}
	if o.json {
		return writeJSON(out, map[string]string{"clientConfig": o.clientConfig, "message": message})
	}
	_, err = fmt.Fprintf(out, "Client settings: %s\n%s\n", o.clientConfig, message)
	return err
}

func tlsSetupError(err error, issuer bool) error {
	var verification *tls.CertificateVerificationError
	if !errors.As(err, &verification) {
		return nil
	}
	flag, service := "--certificate-authority", "Platform"
	if issuer {
		flag, service = "--issuer-certificate-authority", "OIDC"
	}
	var unknown x509.UnknownAuthorityError
	if errors.As(err, &unknown) {
		return fmt.Errorf("%s TLS certificate is not trusted; obtain the CA certificate from your administrator and configure %s CA.pem with infractl configure (or trust it through your operating system); do not disable verification", service, flag)
	}
	return fmt.Errorf("%s TLS certificate verification failed; check the configured hostname, certificate SANs, validity dates, and administrator-provided CA", service)
}
