package server

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"strings"

	"gopkg.in/yaml.v3"
)

// HealthcheckCommand is the argument that makes the binary probe its own /health
// endpoint and exit, which is what the container HEALTHCHECK runs.
const HealthcheckCommand = "healthcheck"

// HealthURL builds the URL of the /health endpoint for a server listening on
// listening under contextPath. A wildcard or empty host is probed on loopback.
func HealthURL(listening string, contextPath string) (string, error) {
	host, port, err := net.SplitHostPort(listening)
	if err != nil {
		return "", fmt.Errorf("invalid listening address %q: %w", listening, err)
	}

	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}

	path := strings.TrimSuffix(contextPath, "/") + "/health"
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}

	return "http://" + net.JoinHostPort(host, port) + path, nil
}

// RunHealthcheck reads the server block of the config at configPath and probes the
// /health endpoint it describes, returning an error unless it answers 200. It reads
// the file directly instead of through config.LoadConfig, so a probe every 30s does
// not reconfigure the logger or write startup lines into Docker's health log.
func RunHealthcheck(configPath string, client *http.Client) error {
	data, err := os.ReadFile(configPath)
	if err != nil {
		return fmt.Errorf("read config: %w", err)
	}

	var cfg struct {
		Server struct {
			Listening   string `yaml:"listening"`
			ContextPath string `yaml:"context-path"`
		} `yaml:"server"`
	}
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return fmt.Errorf("parse config: %w", err)
	}

	url, err := HealthURL(cfg.Server.Listening, cfg.Server.ContextPath)
	if err != nil {
		return err
	}

	resp, err := client.Get(url)
	if err != nil {
		return fmt.Errorf("probe %s: %w", url, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return errors.New("probe " + url + ": unexpected status " + resp.Status)
	}

	return nil
}
