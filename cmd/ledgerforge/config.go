package main

import (
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strconv"
	"strings"

	"github.com/devaccuracy/ledgerforge/v2/internal/httpapi"
)

// config comes from the environment only. Errors never quote a value that may be secret.
type config struct {
	databaseURL         string
	listen              string
	operatorListen      string
	clientIPHeader      string
	operatorToken       string
	signingKey          string
	trustedKeys         []string // base64 Ed25519 public keys
	maxConns            int32
	logLevel            slog.Level
	mcpEnabled          bool
	webhookAllowPrivate bool
	rateLimit           float64
}

var knownVariables = []string{"LF_DATABASE_URL", "LF_LISTEN", "LF_OPERATOR_LISTEN", "LF_CLIENT_IP_HEADER", "LF_OPERATOR_TOKEN", "LF_SIGNING_KEY", "LF_TRUSTED_KEYS", "LF_MAX_CONNS",
	"LF_LOG_LEVEL", "LF_MCP_ENABLED", "LF_WEBHOOK_ALLOW_PRIVATE", "LF_RATE_LIMIT_RPS", "LF_V1_DATABASE_URL"}

// unknownVariables returns the names, never the values, of LF_ variables that nothing reads.
func unknownVariables(environ []string) []string {
	var out []string
	for _, pair := range environ {
		name, _, _ := strings.Cut(pair, "=")
		if strings.HasPrefix(name, "LF_") && !slices.Contains(knownVariables, name) {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

func loadConfig(getenv func(string) string) (config, error) {
	c := config{
		databaseURL:    getenv("LF_DATABASE_URL"),
		listen:         getenv("LF_LISTEN"),
		operatorListen: getenv("LF_OPERATOR_LISTEN"),
		clientIPHeader: getenv("LF_CLIENT_IP_HEADER"),
		operatorToken:  getenv("LF_OPERATOR_TOKEN"),
		signingKey:     getenv("LF_SIGNING_KEY"),
		trustedKeys:    splitList(getenv("LF_TRUSTED_KEYS")),
		mcpEnabled:     true,
	}
	var errs []error
	if c.databaseURL == "" {
		errs = append(errs, errors.New("LF_DATABASE_URL is required"))
	}
	if c.listen == "" {
		c.listen = ":8420"
	}
	if c.operatorToken != "" && len(c.operatorToken) < httpapi.MinOperatorToken {
		errs = append(errs, fmt.Errorf("LF_OPERATOR_TOKEN must have at least %d characters", httpapi.MinOperatorToken))
	}
	if c.operatorListen != "" && c.operatorToken == "" {
		errs = append(errs, errors.New("LF_OPERATOR_LISTEN needs LF_OPERATOR_TOKEN"))
	}
	if v := getenv("LF_MAX_CONNS"); v != "" {
		n, err := strconv.ParseInt(v, 10, 32)
		if err != nil || n < 1 {
			errs = append(errs, fmt.Errorf("LF_MAX_CONNS must be a positive integer, not %q", v))
		}
		c.maxConns = int32(n)
	}
	if v := getenv("LF_LOG_LEVEL"); v != "" {
		if err := c.logLevel.UnmarshalText([]byte(v)); err != nil {
			errs = append(errs, fmt.Errorf("LF_LOG_LEVEL must be debug, info, warn or error, not %q", v))
		}
	}
	for name, dst := range map[string]*bool{"LF_MCP_ENABLED": &c.mcpEnabled, "LF_WEBHOOK_ALLOW_PRIVATE": &c.webhookAllowPrivate} {
		if v := getenv(name); v != "" {
			b, err := strconv.ParseBool(v)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s must be true or false, not %q", name, v))
			}
			*dst = b
		}
	}
	if v := getenv("LF_RATE_LIMIT_RPS"); v != "" {
		f, err := strconv.ParseFloat(v, 64)
		if err != nil || !(f >= 0) || math.IsInf(f, 0) {
			errs = append(errs, fmt.Errorf("LF_RATE_LIMIT_RPS must be a number of requests per second, not %q", v))
		}
		c.rateLimit = f
	}
	return c, errors.Join(errs...)
}

// splitList reads a comma-separated list, ignoring spaces and empty items.
func splitList(s string) []string {
	var out []string
	for item := range strings.SplitSeq(s, ",") {
		if item = strings.TrimSpace(item); item != "" {
			out = append(out, item)
		}
	}
	return out
}
