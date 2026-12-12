// Package config holds the runtime configuration, read from PLATFORM_*
// environment variables.
package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Config is read once at startup and not changed afterwards.
type Config struct {
	// Root holds all state. The control plane runs in a container but creates
	// sibling containers with bind mounts, so this path must be identical on
	// the host and inside the control-plane container.
	Root string

	SecretKey         string
	CookieSecure      bool
	SessionMaxAgeDays int
	// PublicURL is the base URL users reach the platform at. Only needed when it
	// can't be derived from the request (OIDC redirect URIs).
	PublicURL string

	// Single sign-on with an OIDC provider such as Keycloak (off when the issuer is unset).
	OIDCIssuer        string
	OIDCClientID      string
	OIDCClientSecret  string
	OIDCScopes        string
	OIDCAdminRole     string // realm/client role or group that makes an admin
	OIDCPublisherRole string // may create + deploy own projects
	OIDCButtonLabel   string
	OIDCSessionHours  int // then re-checked with the provider
	// ForwardAccessTokens keeps each single sign-on login's tokens (encrypted)
	// and passes the viewer's access token to apps whose platform.toml sets
	// `[app] forward_access_token = true`.
	ForwardAccessTokens bool
	// LocalLogin allows username/password accounts: "all", "admins" (break-glass
	// only) or "off".
	LocalLogin string

	// Public site for people outside the LAN (off unless both URL and issuer are
	// set); see package site.
	PublicSiteURL          string
	PublicOIDCIssuer       string
	PublicOIDCClientID     string
	PublicOIDCClientSecret string
	// PublicOIDCAdminURL is the public realm's admin REST API, for finding people
	// to share with. A public Keycloak host name usually doesn't serve /admin.
	PublicOIDCAdminURL     string
	PublicOIDCSessionHours int

	DockerNetwork string
	ImagePrefix   string
	RBaseImage    string
	PyBaseImage   string
	ContainerUID  int // the unprivileged user baked into the base images

	Timezone            string
	MaxConcurrentBuilds int
	MaxConcurrentJobs   int
	MaxRunningApps      int
	DefaultIdleTimeout  string
	DefaultAppMemory    string
	DefaultJobMemory    string
	DefaultJobTimeout   string
	AppCPUs             float64
	JobCPUs             float64
	ReaperInterval      int // seconds
	KeepRunsPerJob      int
	KeepDeployments     int
	KeepReportVersions  int

	SMTPHost     string
	SMTPPort     int
	SMTPUser     string
	SMTPPassword string
	SMTPFrom     string
	NotifyEmail  string

	location *time.Location
}

// Load reads the configuration from the environment.
func Load() (*Config, error) {
	var errs []error
	str := func(name, def string) string {
		if v, ok := os.LookupEnv("PLATFORM_" + name); ok {
			return v
		}
		return def
	}
	integer := func(name string, def int) int {
		v, ok := os.LookupEnv("PLATFORM_" + name)
		if !ok {
			return def
		}
		n, err := strconv.Atoi(strings.TrimSpace(v))
		if err != nil {
			errs = append(errs, fmt.Errorf("PLATFORM_%s: %q is not a whole number", name, v))
		}
		return n
	}
	float := func(name string, def float64) float64 {
		v, ok := os.LookupEnv("PLATFORM_" + name)
		if !ok {
			return def
		}
		f, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
		if err != nil {
			errs = append(errs, fmt.Errorf("PLATFORM_%s: %q is not a number", name, v))
		}
		return f
	}
	boolean := func(name string, def bool) bool {
		v, ok := os.LookupEnv("PLATFORM_" + name)
		if !ok {
			return def
		}
		switch strings.ToLower(strings.TrimSpace(v)) {
		case "1", "true", "yes", "on", "t", "y":
			return true
		case "0", "false", "no", "off", "f", "n":
			return false
		}
		errs = append(errs, fmt.Errorf("PLATFORM_%s: %q is not true or false", name, v))
		return def
	}

	c := &Config{
		Root:              str("ROOT", "/var/lib/platform"),
		SecretKey:         str("SECRET_KEY", "change-me"),
		CookieSecure:      boolean("COOKIE_SECURE", false),
		SessionMaxAgeDays: integer("SESSION_MAX_AGE_DAYS", 14),
		PublicURL:         str("PUBLIC_URL", ""),

		OIDCIssuer:          str("OIDC_ISSUER", ""),
		OIDCClientID:        str("OIDC_CLIENT_ID", "platform"),
		OIDCClientSecret:    str("OIDC_CLIENT_SECRET", ""),
		OIDCScopes:          str("OIDC_SCOPES", "openid profile email"),
		OIDCAdminRole:       str("OIDC_ADMIN_ROLE", "platform-admin"),
		OIDCPublisherRole:   str("OIDC_PUBLISHER_ROLE", "platform-publisher"),
		OIDCButtonLabel:     str("OIDC_BUTTON_LABEL", "Log in with Keycloak"),
		OIDCSessionHours:    integer("OIDC_SESSION_HOURS", 12),
		ForwardAccessTokens: boolean("FORWARD_ACCESS_TOKENS", false),
		LocalLogin:          str("LOCAL_LOGIN", "all"),

		PublicSiteURL:          str("PUBLIC_SITE_URL", ""),
		PublicOIDCIssuer:       str("PUBLIC_OIDC_ISSUER", ""),
		PublicOIDCClientID:     str("PUBLIC_OIDC_CLIENT_ID", "minihost"),
		PublicOIDCClientSecret: str("PUBLIC_OIDC_CLIENT_SECRET", ""),
		PublicOIDCAdminURL:     str("PUBLIC_OIDC_ADMIN_URL", ""),
		PublicOIDCSessionHours: integer("PUBLIC_OIDC_SESSION_HOURS", 2),

		DockerNetwork: str("DOCKER_NETWORK", "platform"),
		ImagePrefix:   str("IMAGE_PREFIX", "platform"),
		RBaseImage:    str("R_BASE_IMAGE", "platform/r-base:latest"),
		PyBaseImage:   str("PY_BASE_IMAGE", "platform/py-base:latest"),
		ContainerUID:  integer("CONTAINER_UID", 10001),

		Timezone:            str("TIMEZONE", "UTC"),
		MaxConcurrentBuilds: integer("MAX_CONCURRENT_BUILDS", 2),
		MaxConcurrentJobs:   integer("MAX_CONCURRENT_JOBS", 4),
		MaxRunningApps:      integer("MAX_RUNNING_APPS", 10),
		DefaultIdleTimeout:  str("DEFAULT_IDLE_TIMEOUT", "30m"),
		DefaultAppMemory:    str("DEFAULT_APP_MEMORY", "2g"),
		DefaultJobMemory:    str("DEFAULT_JOB_MEMORY", "4g"),
		DefaultJobTimeout:   str("DEFAULT_JOB_TIMEOUT", "1h"),
		AppCPUs:             float("APP_CPUS", 2),
		JobCPUs:             float("JOB_CPUS", 4),
		ReaperInterval:      integer("REAPER_INTERVAL_SECONDS", 60),
		KeepRunsPerJob:      integer("KEEP_RUNS_PER_JOB", 50),
		KeepDeployments:     integer("KEEP_DEPLOYMENTS", 5),
		KeepReportVersions:  integer("KEEP_REPORT_VERSIONS", 20),

		SMTPHost:     str("SMTP_HOST", ""),
		SMTPPort:     integer("SMTP_PORT", 587),
		SMTPUser:     str("SMTP_USER", ""),
		SMTPPassword: str("SMTP_PASSWORD", ""),
		SMTPFrom:     str("SMTP_FROM", "platform@localhost"),
		NotifyEmail:  str("NOTIFY_EMAIL", ""),
	}
	loc, err := time.LoadLocation(c.Timezone)
	if err != nil {
		errs = append(errs, fmt.Errorf("PLATFORM_TIMEZONE: unknown timezone %q", c.Timezone))
	}
	c.location = loc
	for name, n := range map[string]int{"MAX_CONCURRENT_BUILDS": c.MaxConcurrentBuilds,
		"MAX_CONCURRENT_JOBS": c.MaxConcurrentJobs, "REAPER_INTERVAL_SECONDS": c.ReaperInterval} {
		if n < 1 {
			errs = append(errs, fmt.Errorf("PLATFORM_%s must be at least 1", name))
		}
	}
	switch c.LocalLogin {
	case "all", "admins", "off":
	default:
		errs = append(errs, fmt.Errorf("PLATFORM_LOCAL_LOGIN: use all, admins or off, not %q", c.LocalLogin))
	}
	return c, errors.Join(errs...)
}

// Location is the platform's timezone.
func (c *Config) Location() *time.Location {
	if c.location == nil {
		return time.UTC
	}
	return c.location
}

func (c *Config) OIDCEnabled() bool { return c.OIDCIssuer != "" }

func (c *Config) PublicSiteEnabled() bool {
	return c.PublicSiteURL != "" && c.PublicOIDCIssuer != ""
}

// PublicSiteHost is the lower-case host name of the public site, "" when it is off.
func (c *Config) PublicSiteHost() string {
	if !c.PublicSiteEnabled() {
		return ""
	}
	return hostOf(c.PublicSiteURL)
}

// InternalSiteHost is the lower-case host name of the internal site, "" when
// PLATFORM_PUBLIC_URL isn't set.
func (c *Config) InternalSiteHost() string { return hostOf(c.PublicURL) }

func hostOf(address string) string {
	u, err := url.Parse(address)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

func (c *Config) DBPath() string     { return filepath.Join(c.Root, "db", "platform.sqlite") }
func (c *Config) LogsDir() string    { return filepath.Join(c.Root, "logs") }
func (c *Config) BuildsDir() string  { return filepath.Join(c.Root, "builds") }
func (c *Config) DataDir() string    { return filepath.Join(c.Root, "data") }
func (c *Config) SitesDir() string   { return filepath.Join(c.Root, "sites") }
func (c *Config) BackupsDir() string { return filepath.Join(c.Root, "backups") }

// EnsureDirs creates the state directories.
func (c *Config) EnsureDirs() error {
	for _, d := range []string{filepath.Dir(c.DBPath()), c.LogsDir(), c.BuildsDir(), c.DataDir(),
		c.SitesDir(), filepath.Join(c.Root, "git"), c.BackupsDir()} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}
	return nil
}
