// Copyright 2026 XTX Markets Technologies Limited
//
// SPDX-License-Identifier: GPL-2.0-or-later

package main

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/XTXMarkets/ternfs/go/core/log"
	"github.com/XTXMarkets/ternfs/go/nfsd/internal/server"
	"github.com/XTXMarkets/ternfs/go/nfsd/internal/vfs"
)

// usage is nfsd's command line: every setting is in the config file.
const usage = "usage: nfsd -config FILE"

// config holds every setting of the daemon, read from the JSON file named
// by -config.
type config struct {
	// Addr is the NFS listen address.
	Addr string `json:"addr"`
	// Root is a local directory to export, for testing. Exactly one of
	// Root and Registry is set.
	Root string `json:"root"`
	// Registry is the address of the TernFS registry to export.
	Registry string `json:"registry"`
	// Exports are the directories clients may reach; at least one is
	// required, and "/" exports the whole filesystem. The directories
	// above an export list only the way down to it. An entry of type
	// "exclude" is a directory inside an export that clients may not
	// reach.
	Exports []export `json:"exports"`
	// HandleSecret is where the secret that signs every filehandle is.
	// Without it a filehandle is a bare inode id, which a client can
	// forge to reach any inode, exported or not.
	HandleSecret *secretSource `json:"handle_secret"`
	// handleSecret is the secret HandleSecret names, read by validate.
	handleSecret []byte
	// Staging is the staging directory: writes, sessions and client
	// records. Required.
	Staging string `json:"staging"`
	// Verbose logs NFS requests and responses.
	Verbose bool `json:"verbose"`
	// ReadOnly refuses every change to the filesystem; staging then holds
	// only sessions and client records.
	ReadOnly bool `json:"read_only"`
	// Owner and OwnerGroup are the owner and group every file reports:
	// user@domain or group@domain, with the clients' idmap domain, or a
	// numeric id.
	Owner      string `json:"owner"`
	OwnerGroup string `json:"owner_group"`
	// Dmask and Fmask are the permission bits every directory and every
	// file leaves out of the mode 0777 it reports.
	Dmask modeMask `json:"dmask"`
	Fmask modeMask `json:"fmask"`
	// AllowMinor2 also accepts NFSv4.2 COMPOUNDs, served as NFSv4.1 with
	// every 4.2 operation unsupported.
	AllowMinor2 bool `json:"allow_minor_version_2"`
	// ReplyWorkMiB is the memory reserved for replies in flight across all
	// connections, in MiB; requests beyond it wait.
	ReplyWorkMiB int `json:"reply_work_budget_mib"`
	// MaxInFlight is the most requests admitted per TCP connection.
	MaxInFlight int `json:"max_in_flight_per_connection"`
	// InfluxOrigin is the base URL of the metrics store accepting InfluxDB
	// line protocol; empty disables metrics. InfluxOrg and InfluxBucket
	// are the org and bucket.
	InfluxOrigin string `json:"influx_db_origin"`
	InfluxOrg    string `json:"influx_db_org"`
	InfluxBucket string `json:"influx_db_bucket"`
	// Filesystem names the served filesystem, the filesystem tag on every
	// metric; required with InfluxOrigin.
	Filesystem string `json:"filesystem"`
	// Instance is the instance tag on every metric, and the xmon app
	// instance; the short hostname and NFS port if empty.
	Instance string `json:"instance"`
	// MetricsInterval is how often metrics are pushed.
	MetricsInterval duration `json:"metrics_interval"`
	// StatusAddr serves the read-only diagnostics API (JSON over HTTP);
	// off if empty.
	StatusAddr string `json:"status_addr"`
	// Xmon is the xmon address; none if empty.
	Xmon string `json:"xmon"`
	// XmonAppType picks the xmon rota and schedule.
	XmonAppType string `json:"xmon_app_type"`
}

// export is one directory clients may reach, or one inside such a
// directory that they may not.
type export struct {
	// Path is the directory's absolute path in the served filesystem.
	Path string `json:"path"`
	// Type is exportType, or left out, for a directory clients may reach,
	// and excludeType for one they may not. The order of the entries does
	// not matter: an exclude applies to the export it is inside.
	Type string `json:"type,omitempty"`
}

const (
	exportType  = "export"
	excludeType = "exclude"
)

// secretSource says where a secret is: exactly one of Value and File is
// set. The secret is hex digits wherever it is.
type secretSource struct {
	// Value is the secret itself.
	Value string `json:"value"`
	// File is a file holding the secret.
	File string `json:"file"`
}

// read returns the secret, at least vfs.MinHandleSecretSize bytes. Its
// errors do not quote the secret.
func (s *secretSource) read() ([]byte, error) {
	text := s.Value
	switch {
	case (s.Value == "") == (s.File == ""):
		return nil, errors.New("exactly one of value and file is required")
	case s.File != "":
		data, err := os.ReadFile(s.File)
		if err != nil {
			return nil, err
		}
		text = strings.TrimSpace(string(data))
	}
	secret, err := hex.DecodeString(text)
	switch {
	case err != nil:
		return nil, errors.New("the secret is not an even number of hex digits")
	case len(secret) < vfs.MinHandleSecretSize:
		return nil, fmt.Errorf("the secret is %d bytes, fewer than %d", len(secret), vfs.MinHandleSecretSize)
	}
	return secret, nil
}

// modeMask is permission bits written in JSON as a string of octal digits,
// such as "022".
type modeMask uint32

func (m *modeMask) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err == nil {
		if v, err := strconv.ParseUint(s, 8, 32); err == nil && v <= 0o777 {
			*m = modeMask(v)
			return nil
		}
	}
	// The decoder names the key only in an UnmarshalTypeError.
	return &json.UnmarshalTypeError{Value: string(b), Type: reflect.TypeFor[modeMask]()}
}

// duration is a time.Duration written in JSON as a Go duration string,
// such as "30s".
type duration time.Duration

func (d *duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err == nil {
		if v, err := time.ParseDuration(s); err == nil {
			*d = duration(v)
			return nil
		}
	}
	// The decoder names the key only in an UnmarshalTypeError.
	return &json.UnmarshalTypeError{Value: string(b), Type: reflect.TypeFor[time.Duration]()}
}

func defaultConfig() config {
	return config{
		Addr:            ":2049",
		Owner:           "nobody",
		OwnerGroup:      "nogroup",
		Dmask:           0o022,
		Fmask:           0o133,
		ReplyWorkMiB:    server.DefaultReplyWorkBudgetMiB,
		MaxInFlight:     server.DefaultMaxInFlightPerConn,
		MetricsInterval: duration(defaultMetricsInterval),
		XmonAppType:     string(log.XMON_DAYTIME),
	}
}

// parseConfig parses args, which hold only -config FILE, and returns the
// defaults overridden by the file.
func parseConfig(fs *flag.FlagSet, args []string) (config, error) {
	path := fs.String("config", "", "JSON file holding the settings; see README.md")
	fs.Usage = func() {
		fmt.Fprintln(fs.Output(), usage)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		return config{}, err
	}
	// Rejecting a mistyped command line here, before any directory or
	// listener is touched, keeps it from starting a server.
	if fs.NArg() > 0 {
		return config{}, fmt.Errorf("unexpected arguments: %v\n%s", fs.Args(), usage)
	}
	if *path == "" {
		return config{}, errors.New(usage)
	}
	cfg := defaultConfig()
	if err := cfg.load(*path); err != nil {
		return cfg, err
	}
	return cfg, cfg.validate(*path)
}

// exportPaths returns the paths of the exports, in order.
func (c *config) exportPaths() []string {
	var paths []string
	for _, e := range c.Exports {
		if e.Type != excludeType {
			paths = append(paths, e.Path)
		}
	}
	return paths
}

// excludePaths returns the paths of the excluded directories, in order.
func (c *config) excludePaths() []string {
	var paths []string
	for _, e := range c.Exports {
		if e.Type == excludeType {
			paths = append(paths, e.Path)
		}
	}
	return paths
}

// load sets the settings the JSON file at path names. An unknown key is an
// error.
func (c *config) load(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("reading config file: %w", err)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(c); err != nil {
		return fmt.Errorf("config file %s: %w", path, err)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return fmt.Errorf("config file %s: data after the top-level object", path)
	}
	return nil
}

// validate rejects settings the server cannot run with, naming the key and
// the config file at path. It also reads the handle secret.
func (c *config) validate(path string) error {
	errorf := func(format string, args ...any) error {
		return fmt.Errorf("config file %s: %s", path, fmt.Sprintf(format, args...))
	}
	switch {
	case c.Staging == "":
		return errorf("staging is required")
	case (c.Root == "") == (c.Registry == ""):
		return errorf("exactly one of root (a local directory) and registry (TernFS) is required")
	case c.ReplyWorkMiB <= 0:
		return errorf("reply_work_budget_mib must be positive")
	case c.MaxInFlight <= 0:
		return errorf("max_in_flight_per_connection must be positive")
	case c.Owner == "":
		return errorf("owner must not be empty")
	case c.OwnerGroup == "":
		return errorf("owner_group must not be empty")
	case c.InfluxOrigin != "" && c.Filesystem == "":
		return errorf("filesystem is required with influx_db_origin")
	}
	for _, e := range c.Exports {
		switch e.Type {
		case "", exportType, excludeType:
		default:
			return errorf("exports: %q has type %q, which is not %s or %s", e.Path, e.Type, exportType, excludeType)
		}
	}
	if len(c.exportPaths()) == 0 {
		return errorf(`exports is required; [{"path": "/"}] exports the whole filesystem`)
	}
	if err := vfs.CheckExports(c.exportPaths(), c.excludePaths()); err != nil {
		return errorf("exports: %v", err)
	}
	if c.HandleSecret != nil {
		secret, err := c.HandleSecret.read()
		if err != nil {
			return errorf("handle_secret: %v", err)
		}
		c.handleSecret = secret
	}
	switch log.XmonAppType(c.XmonAppType) {
	case log.XMON_NEVER, log.XMON_DAYTIME, log.XMON_CRITICAL:
	default:
		return errorf("xmon_app_type %q is not %s, %s or %s",
			c.XmonAppType, log.XMON_NEVER, log.XMON_DAYTIME, log.XMON_CRITICAL)
	}
	return nil
}
