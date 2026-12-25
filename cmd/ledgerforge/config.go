package main

import (
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strconv"
	"time"

	"github.com/devaccuracy/ledgerforge/v2/internal/httpapi"
)

// config comes from the environment only. Errors never quote a value that may be secret.
type config struct {
	databaseURL         string
	listen              string
	operatorToken       string
	signingKey          string
	unsignedBefore      time.Time // checkpoints created earlier may be unsigned
	maxConns            int32
	logLevel            slog.Level
	mcpEnabled          bool
	webhookAllowPrivate bool
	rateLimit           float64
}

func loadConfig(getenv func(string) string) (config, error) {
	c := config{
		databaseURL:   getenv("LF_DATABASE_URL"),
		listen:        getenv("LF_LISTEN"),
		operatorToken: getenv("LF_OPERATOR_TOKEN"),
		signingKey:    getenv("LF_SIGNING_KEY"),
		trustedKeys:   splitList(getenv("LF_TRUSTED_KEYS")),
		mcpEnabled:    true,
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
	if v := getenv("LF_UNSIGNED_BEFORE"); v != "" {
		t, err := time.Parse(time.RFC3339, v)
		if err != nil {
			errs = append(errs, fmt.Errorf("LF_UNSIGNED_BEFORE must be an RFC 3339 time, not %q", v))
		}
		c.unsignedBefore = t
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
