package main

import (
	"cmp"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"strconv"
	"strings"
)

// config is EcoBridge's settings, every one from an ECO_ variable, the only
// ones signalbot passes an addon server called eco.
type config struct {
	StateDir      string // ECO_STATE_DIR: where eco.json and the log are kept
	MCPURL        string // ECO_MCP_URL: ecobot-mcp's MCP endpoint
	Token         string // ECO_TOKEN: its bearer token; never logged
	IrrigationURL string // ECO_IRRIGATION_MCP_URL: irrigation-mcp's, for its alerts; "" for none
	MemLimit      int64  // ECO_MEMLIMIT, in bytes
}

// The defaults of the settings.
const (
	defaultMCPURL   = "http://127.0.0.1:8765/mcp?charts=png"
	defaultMemLimit = "64MiB"
)

// loadConfig reads the settings through getenv (os.Getenv), failing with a
// message that names the setting. It never says what a URL or the token is.
func loadConfig(getenv func(string) string) (config, error) {
	c := config{
		StateDir:      strings.TrimSpace(getenv("ECO_STATE_DIR")),
		MCPURL:        cmp.Or(strings.TrimSpace(getenv("ECO_MCP_URL")), defaultMCPURL),
		Token:         strings.TrimSpace(getenv("ECO_TOKEN")),
		IrrigationURL: strings.TrimSpace(getenv("ECO_IRRIGATION_MCP_URL")),
	}
	var errs []error
	if c.StateDir == "" {
		errs = append(errs, errors.New("ECO_STATE_DIR is not set: signalbot sets it for an addon called eco from its own state directory, or set it to a directory EcoBridge may create or write"))
	}
	var err error
	if c.MemLimit, err = parseSize(cmp.Or(strings.TrimSpace(getenv("ECO_MEMLIMIT")), defaultMemLimit)); err != nil {
		errs = append(errs, fmt.Errorf("ECO_MEMLIMIT: %v", err))
	}
	if err := checkURL(c.MCPURL); err != nil {
		errs = append(errs, fmt.Errorf("ECO_MCP_URL %v", err))
	}
	if c.IrrigationURL != "" {
		if err := checkURL(c.IrrigationURL); err != nil {
			errs = append(errs, fmt.Errorf("ECO_IRRIGATION_MCP_URL %v", err))
		}
	}
	if strings.ContainsAny(c.Token, " \t\r\n") {
		errs = append(errs, errors.New("ECO_TOKEN has a space or line break in it: copy the token alone"))
	}
	return c, errors.Join(errs...)
}

// checkURL fails unless u is an http or https URL with a host and no
// user or password in it. Its message never repeats the URL.
func checkURL(u string) error {
	p, err := url.Parse(u)
	switch {
	case err != nil:
		return errors.New("isn't a URL")
	case p.Scheme != "http" && p.Scheme != "https":
		return errors.New("must start with http:// or https://")
	case p.Host == "":
		return errors.New("has no host")
	case p.User != nil:
		return errors.New("must not hold a user or password: put the token in ECO_TOKEN")
	}
	return nil
}

// sizeUnits are the suffixes parseSize takes, as GOMEMLIMIT does.
var sizeUnits = []struct {
	suffix string
	mult   int64
}{{"TiB", 1 << 40}, {"GiB", 1 << 30}, {"MiB", 1 << 20}, {"KiB", 1 << 10}, {"B", 1}}

// parseSize reads a number of bytes written as GOMEMLIMIT is, such as
// 64MiB or 1GiB.
func parseSize(s string) (int64, error) {
	mult := int64(1)
	num := s
	for _, u := range sizeUnits {
		if n, ok := strings.CutSuffix(s, u.suffix); ok {
			num, mult = n, u.mult
			break
		}
	}
	n, err := strconv.ParseFloat(strings.TrimSpace(num), 64)
	if err != nil || n < 0 || n*float64(mult) >= math.MaxInt64 {
		return 0, fmt.Errorf("%q isn't a size: use a number of bytes with B, KiB, MiB or GiB, such as 64MiB", s)
	}
	if n*float64(mult) < 16<<20 {
		return 0, fmt.Errorf("%q is too small: EcoBridge needs at least 16MiB", s)
	}
	return int64(n * float64(mult)), nil
}

// checkDir creates dir, for EcoBridge's user alone, if it isn't there, and
// fails unless it can be listed and written, leaving nothing.
func checkDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("ECO_STATE_DIR %s can't be created (%v): create it, writable by the bot's user", dir, err)
	}
	if _, err := os.ReadDir(dir); err != nil {
		return fmt.Errorf("ECO_STATE_DIR %s can't be read (%v): make it readable by the bot's user", dir, err)
	}
	f, err := os.CreateTemp(dir, ".check-*")
	if err == nil {
		f.Close()
		err = os.Remove(f.Name())
	}
	if err != nil {
		return fmt.Errorf("ECO_STATE_DIR %s can't be written (%v): make it writable by the bot's user", dir, err)
	}
	return nil
}
