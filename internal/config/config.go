package config

import (
	"bufio"
	"os"
	"strconv"
	"strings"
	"time"
)

// AppVersion — single source for the startup banner and the dashboard.
// Override at build: go build -ldflags "-X zcode2api/internal/config.AppVersion=1.0.1"
var AppVersion = "1.1.5"

// Deployment constants (hardwired; not env-driven). OriginBaseURL and
// ClientVersion are vars only so tests can point them at a mock upstream.
var (
	AccountsDBPath = "data/accounts.db"
	KeysFilePath   = env("ZCODE_KEYS", "tokens.txt")
	OriginBaseURL  = "https://zcode.z.ai"
	ClientVersion  = "4.2.1"
	// platform gates plan offers by client version (empirically proven split).
	BillingClientVersion = "4.2.1"
	DefaultModelID       = "GLM-5.4"
	ClientPlatform       = "darwin-x64"
	ClientOSCategory     = "macos"
	ClientTimezone       = "Europe/Berlin"
	BillingOSVersion     = "Darwin Kernel Version 21.6.0: Mon Jun 24 00:56:10 PDT 2024; root:xnu-8020.240.18.709.2~1/RELEASE_X86_64"
	ChatOSVersion        = "25.1.0"
	ChatUASuffix         = " ai-sdk/anthropic/3.0.81"
	// OfficialProfile (OFFICIAL_PROFILE=1) sends the official ZCode wire shape:
	// system identity blocks, client system as user <system-reminder>,
	// adaptive/effort or 4.2.1 enabled/effort, 128k max_tokens, normalized
	// cache_control, and no unconditional mid-conversation anthropic-beta.
	OfficialProfile = true
	// Official421 flips the profile to the ZCode 4.2.1 observed wire:
	// MCS harness wording (supported by api.z.ai via providerSiteRules),
	// thinking.type=enabled + output_config.effort, ClientVersion 4.2.1,
	// and 128k max_tokens for GLM-5.4/5.3/5.3-Flash/5.2. OFFICIAL_421=0
	// restores the legacy 4.2.0 profile (non-MCS wording, adaptive thinking,
	// ClientVersion 4.2.0) for immediate rollback.
	Official421 = true
	// OfficialMetaContext (OFFICIAL_META_CONTEXT=1) prepends the 4.2.1
	// meta_user <system-reminder> environment/model/date context block.
	// Off by default: the values are proxy-side guesses and only needed for
	// strict fingerprint parity experiments.
	OfficialMetaContext = false
	// ToolMapMode (TOOL_MAP=off|names|auto|full) enables the bidirectional
	// tool-contract mapper. Off by default (exact legacy pass-through).
	//   off   — no tool mapping (default, rollback-safe)
	//   names — map known client tool aliases to official names + descriptions,
	//           keep the client's input_schema and arguments untouched
	//   auto  — full official 4.2.1 contract when the client schema is
	//           compatible (required fields coverable), fallback to names for
	//           exact official names, otherwise leave the tool untouched
	//   full  — same guarded full substitution as auto (incompatible tools are
	//           never broken; they are left untouched)
	ToolMapMode = "off"
)

type Config struct {
	Host           string
	Port           string
	AuthToken      string
	ProxyFile      string
	LoadSwaps      int // LOAD_SWAPS: egress rotations on a load verdict (attempts = swaps+1)
	AccountMaxTry  int // ACCOUNT_MAX_TRY: max accounts tried per client request
	BillingWorkers int
	ClaimWorkers   int           // CLAIM_WORKERS: claim-all parallelism; 0 = BillingWorkers, then captcha cap
	ClaimPause     time.Duration // CLAIM_PAUSE: pause after each account in claim-all (0 = off)
	GatewayKey     string        // GATEWAY_KEY: separate Bearer for /v1/* (empty = AUTH_TOKEN)
	CaptchaOff     bool          // CAPTCHA_MODE=off
	CaptchaTimeout time.Duration
	CaptchaRetries int
	CaptchaMinters int           // CAPTCHA_MINTERS: parallel solver processes (isolated caches)
	CaptchaSolver  string        // CAPTCHA_SOLVER: d3 | node — primary; the other is fallback
	CaptchaD3URL   string        // CAPTCHA_D3_URL
	CaptchaD3Key   string        // CAPTCHA_D3_KEY
	CaptchaD3Proxy bool          // CAPTCHA_D3_PROXY: pass a pool line into the D3 task
	RiskCooldown   time.Duration // RISK_COOLDOWN: bench after a 3012 phase block
	LoadCooldown   time.Duration // LOAD_COOLDOWN: bench after the 3rd load-block (0 = strikes only)
	PrecheckBench  time.Duration // PRECHECK_BENCH: chat-health sweep bench for 3012 accounts
	PrecheckBurst  int           // PRECHECK_BURST: accounts per boot/event precheck sweep (default 10)
	RequestHold    time.Duration // REQUEST_HOLD: hold a client request while the walk retries (0 = fail fast)
	ChatDump       string        // CHAT_DUMP: append full client+origin bodies (empty = off)
}

func LoadConfig() Config {
	c := Config{
		Host:           env("HOST", "127.0.0.1"),
		Port:           env("PORT", "3101"),
		AuthToken:      env("AUTH_TOKEN", "d3vin"),
		ProxyFile:      env("PROXY_FILE", "proxy.txt"),
		LoadSwaps:      4,
		AccountMaxTry:  10,
		BillingWorkers: 8,
		ClaimWorkers:   0,
		ClaimPause:     400 * time.Millisecond,
		GatewayKey:     env("GATEWAY_KEY", ""),
		CaptchaOff:     os.Getenv("CAPTCHA_MODE") == "off",
		CaptchaTimeout: 40 * time.Second,
		CaptchaRetries: 3,
		CaptchaMinters: 8,
		CaptchaSolver:  "d3",
		CaptchaD3URL:   "",
		CaptchaD3Key:   env("CAPTCHA_D3_KEY", ""),
		CaptchaD3Proxy: true,
		RiskCooldown:   6 * time.Hour,
		LoadCooldown:   30 * time.Minute,
		PrecheckBench:  12 * time.Hour,
		PrecheckBurst:  10,
		RequestHold:    10 * time.Minute,
		ChatDump:       strings.TrimSpace(env("CHAT_DUMP", "")),
	}
	if v := os.Getenv("BILLING_WORKERS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			c.BillingWorkers = n
		}
	}
	if v := os.Getenv("CLAIM_WORKERS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			c.ClaimWorkers = n
		}
	}
	if v := os.Getenv("CLAIM_PAUSE"); v != "" {
		if d, err := time.ParseDuration(v); err == nil {
			c.ClaimPause = d
		} else if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			c.ClaimPause = time.Duration(n) * time.Second
		}
	}
	// LOAD_SWAPS=0 is legal: single attempt, no egress rotation
	if v := os.Getenv("LOAD_SWAPS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			c.LoadSwaps = n
		}
	}
	if v := os.Getenv("ACCOUNT_MAX_TRY"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			c.AccountMaxTry = n
		}
	}
	if v := env("CAPTCHA_SOLVE_TIMEOUT", ""); v != "" {
		if d := envDuration(v); d > 0 {
			c.CaptchaTimeout = d
		}
	}
	if v := os.Getenv("CAPTCHA_RETRIES"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			c.CaptchaRetries = n
		}
	}
	if v := os.Getenv("CAPTCHA_MINTERS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 1 {
			c.CaptchaMinters = n
		}
	}
	c.CaptchaSolver = parseCaptchaSolver(env("CAPTCHA_SOLVER", c.CaptchaSolver))
	if v := strings.TrimSpace(env("CAPTCHA_D3_URL", "")); v != "" {
		c.CaptchaD3URL = strings.TrimRight(v, "/")
	}
	switch strings.ToLower(env("CAPTCHA_D3_PROXY", "1")) {
	case "0", "false", "off", "no":
		c.CaptchaD3Proxy = false
	}
	// RISK_COOLDOWN: how long a WAF-phase-blocked (3012) account stays out
	// of rotation before anyone looks at it again
	if v := env("RISK_COOLDOWN", ""); v != "" {
		if d := envDuration(v); d > 0 {
			c.RiskCooldown = d
		}
	}
	// LOAD_COOLDOWN: bench after the 3rd all-egress load block. 0 keeps
	// the strike counter and does not hide the account.
	if v := env("LOAD_COOLDOWN", ""); v != "" {
		if d := envDuration(v); d >= 0 {
			c.LoadCooldown = d
		}
	}
	// PRECHECK_BENCH: how long the chat precheck benches an account whose
	// health probe got 2×3012 (the sweep re-checks and restores earlier)
	if v := env("PRECHECK_BENCH", ""); v != "" {
		if d := envDuration(v); d > 0 {
			c.PrecheckBench = d
		}
	}
	if v := os.Getenv("PRECHECK_BURST"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			c.PrecheckBurst = n
		}
	}
	// ZCode 4.2.0 fingerprint knobs: official clients send the host timezone
	// (Intl) and os.release(); keep them env-overridable for per-proxy regions.
	if v := strings.TrimSpace(os.Getenv("CLIENT_TIMEZONE")); v != "" {
		ClientTimezone = v
	}
	if v := strings.TrimSpace(os.Getenv("CLIENT_OS_VERSION")); v != "" {
		ChatOSVersion = v
	}
	if v := strings.ToLower(strings.TrimSpace(os.Getenv("OFFICIAL_PROFILE"))); v != "" {
		switch v {
		case "0", "false", "off", "no":
			OfficialProfile = false
		case "1", "true", "on", "yes":
			OfficialProfile = true
		}
	}
	if v := strings.ToLower(strings.TrimSpace(os.Getenv("OFFICIAL_421"))); v != "" {
		switch v {
		case "0", "false", "off", "no":
			Official421 = false
		case "1", "true", "on", "yes":
			Official421 = true
		}
	}
	if v := strings.ToLower(strings.TrimSpace(os.Getenv("OFFICIAL_META_CONTEXT"))); v != "" {
		switch v {
		case "0", "false", "off", "no":
			OfficialMetaContext = false
		case "1", "true", "on", "yes":
			OfficialMetaContext = true
		}
	}
	if v := strings.ToLower(strings.TrimSpace(os.Getenv("TOOL_MAP"))); v != "" {
		switch v {
		case "off", "0", "false", "no", "none":
			ToolMapMode = "off"
		case "names", "name":
			ToolMapMode = "names"
		case "auto":
			ToolMapMode = "auto"
		case "full", "1", "true", "on", "yes":
			ToolMapMode = "full"
		default:
			ToolMapMode = "off"
		}
	}
	// ZCODE_CLIENT_VERSION overrides the chat User-Agent / X-ZCode-App-Version.
	// Without an explicit override, OFFICIAL_421=0 restores 4.2.0.
	if v := strings.TrimSpace(os.Getenv("ZCODE_CLIENT_VERSION")); v != "" {
		ClientVersion = v
	} else if Official421 {
		ClientVersion = "4.2.1"
	} else {
		ClientVersion = "4.2.0"
	}
	// REQUEST_HOLD: when every account fails, keep the client request open
	// and re-walk until an account recovers (the client never sees the 529);
	// 0 restores the legacy fail-fast
	if v := env("REQUEST_HOLD", ""); v != "" {
		if d := envDuration(v); d >= 0 {
			c.RequestHold = d
		}
	}
	return c
}

func parseCaptchaSolver(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "node", "happydom", "local":
		return "node"
	default:
		return "d3"
	}
}

func env(k, def string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return def
}

// LoadDotEnv reads .env into the process env (first writer wins: a real
// env var beats the file). A missing file is fine.
func LoadDotEnv() {
	f, err := os.Open(".env")
	if err != nil {
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		v = strings.TrimSpace(v)
		if os.Getenv(k) == "" {
			os.Setenv(k, v)
		}
	}
}

func envDuration(v string) time.Duration {
	if d, err := time.ParseDuration(v); err == nil {
		return d
	}
	if n, err := strconv.Atoi(strings.TrimSuffix(v, "s")); err == nil {
		return time.Duration(n) * time.Second
	}
	return 0
}

// ScrubMitmEnv removes this machine's local-mitmproxy env (http(s)_proxy,
// SSL_CERT_FILE) so Go TLS goes direct with system roots. Idempotent.
func ScrubMitmEnv() {
	for _, k := range []string{
		"http_proxy", "https_proxy", "all_proxy",
		"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY",
		"SSL_CERT_FILE", "SSL_CERT_DIR",
	} {
		os.Unsetenv(k)
	}
}

// LoadKeyFile reads a JWT-per-line keys file.
func LoadKeyFile(path string) []string {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var out []string
	for _, line := range strings.Split(string(b), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		out = append(out, line)
	}
	return out
}
