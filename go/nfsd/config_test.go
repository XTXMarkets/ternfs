// Copyright 2026 XTX Markets Technologies Limited
//
// SPDX-License-Identifier: GPL-2.0-or-later

package main

import (
	"bytes"
	"encoding/hex"
	"flag"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func parseTestConfig(t *testing.T, args ...string) (config, error) {
	t.Helper()
	fs := flag.NewFlagSet("nfsd", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	return parseConfig(fs, args)
}

func writeConfigFile(t *testing.T, contents string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "nfsd.json")
	if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// Keys the file leaves out keep the defaults deployments rely on.
func TestConfigDefaults(t *testing.T) {
	cfg, err := parseTestConfig(t, "-config", writeConfigFile(t, `{"registry": "reg:10001", "staging": "/s", "exports": [{"path": "/"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	want := config{
		Addr:            ":2049",
		Registry:        "reg:10001",
		Staging:         "/s",
		Exports:         []export{{Path: "/"}},
		Owner:           "nobody",
		OwnerGroup:      "nogroup",
		Dmask:           0o022,
		Fmask:           0o133,
		ReplyWorkMiB:    8192,
		MaxInFlight:     64,
		MetricsInterval: duration(10 * time.Second),
		XmonAppType:     "restech_eggsfs.daytime",
	}
	if !reflect.DeepEqual(cfg, want) {
		t.Fatalf("got %+v, want %+v", cfg, want)
	}
}

func TestConfigFile(t *testing.T) {
	path := writeConfigFile(t, `{
		"registry": "reg:10001",
		"staging": "/s",
		"verbose": true,
		"read_only": true,
		"exports": [{"path": "/projects/alpha/private", "type": "exclude"}, {"path": "/projects/alpha"},
			{"path": "/projects/beta", "type": "export"}],
		"reply_work_budget_mib": 1024,
		"metrics_interval": "30s",
		"dmask": "000",
		"fmask": "111"
	}`)
	cfg, err := parseTestConfig(t, "-config", path)
	if err != nil {
		t.Fatal(err)
	}
	want := defaultConfig()
	want.Registry = "reg:10001"
	want.Staging = "/s"
	want.Verbose = true
	want.ReadOnly = true
	want.Exports = []export{{Path: "/projects/alpha/private", Type: "exclude"}, {Path: "/projects/alpha"},
		{Path: "/projects/beta", Type: "export"}}
	want.ReplyWorkMiB = 1024
	want.MetricsInterval = duration(30 * time.Second)
	want.Dmask = 0
	want.Fmask = 0o111
	if !reflect.DeepEqual(cfg, want) {
		t.Fatalf("got %+v, want %+v", cfg, want)
	}
}

// The command line is -config FILE and nothing else.
func TestConfigCommandLine(t *testing.T) {
	path := writeConfigFile(t, `{"registry": "reg:10001", "staging": "/s", "exports": [{"path": "/"}]}`)
	for _, args := range [][]string{
		nil,
		{"-staging", "/s"},
		{"-config", path, "-addr", ":3049"},
		{"-config", path, "extra"},
	} {
		if _, err := parseTestConfig(t, args...); err == nil {
			t.Errorf("%q accepted", args)
		}
	}
}

// An error names the key and the config file.
func TestConfigFileRejected(t *testing.T) {
	for _, tc := range []struct {
		name, contents string
		want           string // PATH stands for the config file's path
	}{
		{"unknown key", `{"staging": "/s", "registry": "r", "v": true}`, `config file PATH: json: unknown field "v"`},
		{"bad duration", `{"metrics_interval": "30"}`, "config file PATH: json: cannot unmarshal \"30\" into Go struct field config.metrics_interval"},
		{"mask not a string", `{"dmask": 22}`, "config file PATH: json: cannot unmarshal 22 into Go struct field config.dmask"},
		{"mask not octal", `{"fmask": "089"}`, "config file PATH: json: cannot unmarshal \"089\" into Go struct field config.fmask"},
		{"mask beyond the permission bits", `{"fmask": "1000"}`, "config file PATH: json: cannot unmarshal \"1000\" into Go struct field config.fmask"},
		{"trailing data", `{} {}`, "config file PATH: data after the top-level object"},
		{"missing required key", `{"registry": "r"}`, "config file PATH: staging is required"},
		{"no exports", `{"staging": "/s", "registry": "r"}`,
			`config file PATH: exports is required; [{"path": "/"}] exports the whole filesystem`},
		{"only excludes", `{"staging": "/s", "registry": "r", "exports": [{"path": "/projects", "type": "exclude"}]}`,
			`config file PATH: exports is required; [{"path": "/"}] exports the whole filesystem`},
		{"unknown export type", `{"staging": "/s", "registry": "r", "exports": [{"path": "/projects", "type": "include"}]}`,
			`config file PATH: exports: "/projects" has type "include", which is not export or exclude`},
		{"overlapping exports", `{"staging": "/s", "registry": "r", "exports": [{"path": "/projects"}, {"path": "/projects/alpha"}]}`,
			`config file PATH: exports: export "/projects/alpha" is inside export "/projects"; exports must be disjoint`},
		{"handle secret from two places", `{"staging": "/s", "registry": "r", "exports": [{"path": "/"}], "handle_secret": {"value": "00112233445566778899aabbccddeeff", "file": "/f"}}`,
			`config file PATH: handle_secret: exactly one of value and file is required`},
		{"handle secret not hex", `{"staging": "/s", "registry": "r", "exports": [{"path": "/"}], "handle_secret": {"value": "not hex digits"}}`,
			`config file PATH: handle_secret: the secret is not an even number of hex digits`},
		{"short handle secret", `{"staging": "/s", "registry": "r", "exports": [{"path": "/"}], "handle_secret": {"value": "0011223344"}}`,
			`config file PATH: handle_secret: the secret is 5 bytes, fewer than 16`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := writeConfigFile(t, tc.contents)
			_, err := parseTestConfig(t, "-config", path)
			want := strings.ReplaceAll(tc.want, "PATH", path)
			if err == nil || !strings.HasPrefix(err.Error(), want) {
				t.Fatalf("got error %v, want one starting %q", err, want)
			}
		})
	}
	path := filepath.Join(t.TempDir(), "missing.json")
	if _, err := parseTestConfig(t, "-config", path); err == nil || !strings.Contains(err.Error(), path) {
		t.Fatalf("got error %v for a missing file", err)
	}
}

// A handle secret is the same hex digits in the config file and in a file.
func TestHandleSecretSources(t *testing.T) {
	dir := t.TempDir()
	secret := bytes.Repeat([]byte{0xc4}, 32)
	secretHex := hex.EncodeToString(secret)
	secretFile := filepath.Join(dir, "secret")
	if err := os.WriteFile(secretFile, []byte(secretHex+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	shortFile := filepath.Join(dir, "short")
	if err := os.WriteFile(shortFile, []byte("00112233\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	parse := func(source string) (config, error) {
		t.Helper()
		return parseTestConfig(t, "-config", writeConfigFile(t,
			`{"registry": "r", "staging": "/s", "exports": [{"path": "/"}], "handle_secret": `+source+`}`))
	}

	for _, source := range []string{`{"value": "` + secretHex + `"}`, `{"file": "` + secretFile + `"}`} {
		if cfg, err := parse(source); err != nil || !bytes.Equal(cfg.handleSecret, secret) {
			t.Errorf("%s: secret %x, %v; want the secret", source, cfg.handleSecret, err)
		}
	}
	for what, source := range map[string]string{
		"a missing file": `{"file": "` + filepath.Join(dir, "missing") + `"}`,
		"a short secret": `{"file": "` + shortFile + `"}`,
	} {
		if _, err := parse(source); err == nil || !strings.Contains(err.Error(), ": handle_secret: ") {
			t.Errorf("%s: %v", what, err)
		}
	}
}
