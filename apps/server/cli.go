package main

import (
	"context"
	"crypto/tls"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/babywbx/kiln/modules/version"
)

func runCLI(args []string, variant string, start func(string) int) int {
	if len(args) > 0 && args[0] == "service" {
		return runServiceCommand(args[1:])
	}
	if code, handled := runAsServiceIfNeeded(args, start); handled {
		return code
	}
	flags := flag.NewFlagSet("kiln", flag.ContinueOnError)
	configPath := flags.String("config", "", "path to kiln.toml or kiln.jsonc")
	showVersion := flags.Bool("version", false, "print version information")
	healthcheck := flags.String("healthcheck", "", "check a health URL or local (loopback port 8080) and exit")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if *showVersion {
		fmt.Printf("kiln version=%s commit=%s built_at=%s variant=%s\n",
			version.Version, version.Commit, version.BuiltAt, variant)
		return 0
	}
	if *healthcheck != "" {
		return runHealthcheck(*healthcheck)
	}
	if strings.TrimSpace(*configPath) == "" {
		fmt.Fprintln(os.Stderr, "kiln: -config is required")
		return 2
	}
	return start(*configPath)
}

func runHealthcheck(target string) int {
	var err error
	if target == "local" {
		ctx, cancel := context.WithTimeout(context.Background(), 2500*time.Millisecond)
		defer cancel()
		err = probeLocalHealth(ctx, 8080)
	} else {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		err = probeHealth(ctx, http.DefaultClient, target)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

func probeLocalHealth(ctx context.Context, port int) error {
	client := &http.Client{
		Transport: &http.Transport{
			TLSClientConfig:   &tls.Config{InsecureSkipVerify: true},
			DisableKeepAlives: true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	endpoint := fmt.Sprintf("://127.0.0.1:%d/healthz", port)
	err := probeHealth(ctx, client, "https"+endpoint)
	if errors.Is(err, http.ErrSchemeMismatch) {
		return probeHealth(ctx, client, "http"+endpoint)
	}
	return err
}

func probeHealth(ctx context.Context, client *http.Client, url string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	response, err := client.Do(req)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return errors.New(response.Status)
	}
	return nil
}
