package config

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Config holds runtime paths and defaults populated from environment variables
// (loaded from .env if present) and overridden by CLI flags.
type Config struct {
	DBPath       string
	PoolDir      string
	ZipsDir      string
	LogsDir      string
	BackupsDir   string
	KeepBackups  int
	ImageCDNBase string
	SitesFile    string

	// MySQL + optional SSH bastion
	MySQLDSN             string
	MySQLTablePrefix     string
	MySQLMapTable        string
	MySQLIDMetaKey       string
	MySQLStubMetaKey     string
	MySQLOrigFileMetaKey string

	SSHHost            string
	SSHUser            string
	SSHKeyPath         string
	SSHKeyPassphrase   string
	SSHPassword        string
	SSHKnownHosts      string
	SSHInsecureHostKey bool

	// Downloader
	Concurrency int
	RPS         float64
	MaxMbps     float64
	MaxAttempts int
	TimeoutSec  int

	// Packer
	ChunkSizeMB int
	MaxFileMB   int
	PackJobs    int
	VIPAllowExt string

	// Importer
	VIPApp             string
	VIPBin             string
	VIPURLBase         string
	ImportMaxRetries   int
	ImportRetryDelay   int
	ImportDelayBetween int
}

// FromEnv constructs Config with sane production defaults overridden by ARCXP_MEDIA_* env vars.
func FromEnv() Config {
	return Config{
		DBPath:       envStr("ARCXP_MEDIA_DB", "media.db"),
		PoolDir:      envStr("ARCXP_MEDIA_POOL_DIR", "pool"),
		ZipsDir:      envStr("ARCXP_MEDIA_ZIPS_DIR", "output_zips"),
		LogsDir:      envStr("ARCXP_MEDIA_LOGS_DIR", "logs"),
		BackupsDir:   envStr("ARCXP_MEDIA_BACKUPS_DIR", "backups"),
		KeepBackups:  envInt("ARCXP_MEDIA_KEEP_BACKUPS", 5),
		ImageCDNBase: strings.TrimRight(envStr("ARCXP_MEDIA_IMAGE_CDN", "https://cloudfront-us-east-1.images.arcpublishing.com"), "/"),
		SitesFile:    envStr("ARCXP_MEDIA_SITES_FILE", ""),

		MySQLDSN:             envStr("ARCXP_MEDIA_MYSQL_DSN", ""),
		MySQLTablePrefix:     envStr("ARCXP_MEDIA_MYSQL_TABLE_PREFIX", "wp_"),
		MySQLMapTable:        envStr("ARCXP_MEDIA_MYSQL_MAP_TABLE", "wp_arcxp_migration_map_post"),
		MySQLIDMetaKey:       envStr("ARCXP_MEDIA_MYSQL_ID_META_KEY", "_arc_id"),
		MySQLStubMetaKey:     envStr("ARCXP_MEDIA_MYSQL_STUB_META_KEY", "_arc_media_stub"),
		MySQLOrigFileMetaKey: envStr("ARCXP_MEDIA_MYSQL_ORIG_FILE_META_KEY", "_arc_original_file"),

		SSHHost:            envStr("ARCXP_MEDIA_SSH_HOST", ""),
		SSHUser:            envStr("ARCXP_MEDIA_SSH_USER", ""),
		SSHKeyPath:         expandHome(envStr("ARCXP_MEDIA_SSH_KEY", "")),
		SSHKeyPassphrase:   envStr("ARCXP_MEDIA_SSH_KEY_PASSPHRASE", ""),
		SSHPassword:        envStr("ARCXP_MEDIA_SSH_PASSWORD", ""),
		SSHKnownHosts:      expandHome(envStr("ARCXP_MEDIA_SSH_KNOWN_HOSTS", "")),
		SSHInsecureHostKey: envBool("ARCXP_MEDIA_SSH_INSECURE_HOST_KEY", false),

		Concurrency: envInt("ARCXP_MEDIA_CONCURRENCY", 64),
		RPS:         envFloat("ARCXP_MEDIA_RPS", 0),
		MaxMbps:     envFloat("ARCXP_MEDIA_MAX_MBPS", 0),
		MaxAttempts: envInt("ARCXP_MEDIA_MAX_ATTEMPTS", 5),
		TimeoutSec:  envInt("ARCXP_MEDIA_TIMEOUT_SEC", 60),

		ChunkSizeMB: envInt("ARCXP_MEDIA_CHUNK_SIZE_MB", 15360),
		MaxFileMB:   envInt("ARCXP_MEDIA_MAX_FILE_MB", 2048),
		PackJobs:    envInt("ARCXP_MEDIA_PACK_JOBS", 4),
		VIPAllowExt: envStr("ARCXP_MEDIA_VIP_ALLOW_EXT", "jpg,jpeg,jpe,png,gif,webp,ico,avif"),

		VIPApp:             envStr("ARCXP_MEDIA_VIP_APP", ""),
		VIPBin:             envStr("ARCXP_MEDIA_VIP_BIN", "vip"),
		VIPURLBase:         strings.TrimRight(envStr("ARCXP_MEDIA_VIP_URL_BASE", ""), "/"),
		ImportMaxRetries:   envInt("ARCXP_MEDIA_IMPORT_MAX_RETRIES", 3),
		ImportRetryDelay:   envInt("ARCXP_MEDIA_IMPORT_RETRY_DELAY_SEC", 60),
		ImportDelayBetween: envInt("ARCXP_MEDIA_IMPORT_DELAY_SEC", 10),
	}
}

func envStr(key, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(key)); v != "" {
		return v
	}
	return fallback
}

func envInt(key string, fallback int) int {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return fallback
	}
	return n
}

func envBool(key string, fallback bool) bool {
	v := strings.ToLower(strings.TrimSpace(os.Getenv(key)))
	switch v {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return fallback
	}
}

func envFloat(key string, fallback float64) float64 {
	v := strings.TrimSpace(os.Getenv(key))
	if v == "" {
		return fallback
	}
	f, err := strconv.ParseFloat(v, 64)
	if err != nil {
		return fallback
	}
	return f
}

func expandHome(p string) string {
	if p == "" || !strings.HasPrefix(p, "~/") {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return p
	}
	return filepath.Join(home, p[2:])
}
