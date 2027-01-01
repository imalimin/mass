package bootstrap

import (
	"encoding/base64"
	"net/netip"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

func fixtureMasterKey() string {
	return base64.StdEncoding.EncodeToString(make([]byte, 32))
}

func fixtureConfigYAML(t *testing.T) []byte {
	t.Helper()
	data, err := os.ReadFile("../../configs/mass.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	return []byte(strings.Replace(string(data), "REPLACE_WITH_32_BYTE_BASE64_KEY", fixtureMasterKey(), 1))
}

func fixtureConfig(t *testing.T) Config {
	t.Helper()
	c, err := ParseConfig(fixtureConfigYAML(t))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func validateServiceConfig(data []byte) error {
	c, err := ParseConfig(data)
	if err != nil {
		return err
	}
	return c.ValidateService()
}

func TestCreativityConfig(t *testing.T) {
	config, err := ParseConfig([]byte("creativity:\n  agent_id: author\n  agent_workspace_id: origin\n"))
	if err != nil || config.Creativity.AgentID != "author" || config.Creativity.AgentWorkspaceID != "origin" {
		t.Fatalf("unexpected creativity config: %+v, %v", config.Creativity, err)
	}
}

func TestWebConfig(t *testing.T) {
	config, err := ParseConfig([]byte("web:\n  icp_number: 京ICP备2026000001号-1\n"))
	if err != nil || config.Web.ICPNumber != "京ICP备2026000001号-1" {
		t.Fatalf("unexpected web config: %+v, %v", config.Web, err)
	}
	if _, err := ParseConfig([]byte("web:\n  unknown_field: x\n")); err == nil {
		t.Fatal("expected unknown web field to be rejected")
	}
}

func TestConfig(t *testing.T) {
	data := fixtureConfigYAML(t)
	if err := validateServiceConfig(data); err != nil {
		t.Fatal(err)
	}
	masterKey := fixtureMasterKey()
	for _, tc := range []struct {
		name string
		data string
	}{
		{"low_target", strings.Replace(string(data), "emergency_target_percent: 80", "emergency_target_percent: 9", 1)},
		{"high_target", strings.Replace(string(data), "emergency_target_percent: 80", "emergency_target_percent: 96", 1)},
		{"missing_secret", strings.Replace(string(data), masterKey, "", 1)},
		{"unknown", string(data) + "unexpected: true\n"},
		{"dsn_env_removed", strings.Replace(string(data), "  dsn:", "  dsn_env:", 1)},
		{"model_env_removed", strings.Replace(string(data), "  framework: \"eino\"", "  model_env: MASS_MODEL\n  framework: \"eino\"", 1)},
		{"api_key_env_removed", strings.Replace(string(data), "  framework: \"eino\"", "  api_key_env: MASS_API_KEY\n  framework: \"eino\"", 1)},
		{"global_model_url_removed", strings.Replace(string(data), "  framework: \"eino\"", "  base_url_env: MODEL_URL\n  framework: \"eino\"", 1)},
		{"multiple_documents", string(data) + "---\nhttp: {}\n"},
		{"duplicate", string(data) + "http: {}\n"},
		{"nonpositive_max_concurrent_runs", strings.Replace(string(data), "runtime:\n", "runtime:\n  max_concurrent_runs: 0\n", 1)},
		{"excessive_max_concurrent_runs", strings.Replace(string(data), "runtime:\n", "runtime:\n  max_concurrent_runs: 1025\n", 1)},
		{"nonpositive_session_idle_ttl", strings.Replace(string(data), "runtime:\n", "runtime:\n  session_idle_ttl: 0s\n", 1)},
		{"nonpositive_model_timeout", strings.Replace(string(data), `timeout: "30m"`, `timeout: "0s"`, 1)},
		{"insecure_remote_cookie", strings.Replace(string(data), "http://127.0.0.1:8080", "http://example.com", 1)},
		{"relative_workspace", strings.Replace(string(data), "/tmp/mass-workspaces", "relative", 1)},
		{"alias", string(data) + "unexpected: &a {x: *a}\n"},
		{"invalid_key", strings.Replace(string(data), masterKey, "not-base64", 1)},
		{"oversize", strings.Repeat("#", (1<<20)+1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := validateServiceConfig([]byte(tc.data)); err == nil {
				t.Fatal("accepted invalid configuration")
			} else if strings.Contains(err.Error(), "not-base64") {
				t.Fatal("secret disclosed in error")
			}
		})
	}
}

func TestModelTimeoutConfiguration(t *testing.T) {
	for _, tc := range []struct {
		yaml string
		want time.Duration
	}{
		{"llm:\n  provider: ark\n", 30 * time.Minute},
		{"llm:\n  timeout: 45m\n", 45 * time.Minute},
	} {
		config, err := ParseConfig([]byte(tc.yaml))
		if err != nil || config.LLM.Timeout != tc.want {
			t.Fatalf("model timeout = %s, want %s, err = %v", config.LLM.Timeout, tc.want, err)
		}
	}
}

func TestRuntimeMemoryLimitsConfig(t *testing.T) {
	def, err := ParseConfig([]byte("runtime:\n  workspace_temp_root: /tmp/mass\n"))
	if err != nil {
		t.Fatalf("ParseConfig defaults: %v", err)
	}
	if def.Runtime.SessionIdleTTL != 2*time.Minute {
		t.Fatalf("default session_idle_ttl = %s, want 2m", def.Runtime.SessionIdleTTL)
	}
	if def.Runtime.MaxConcurrentRuns != 16 {
		t.Fatalf("default max_concurrent_runs = %d, want 16", def.Runtime.MaxConcurrentRuns)
	}

	custom, err := ParseConfig([]byte("runtime:\n  session_idle_ttl: 90s\n  max_concurrent_runs: 8\n"))
	if err != nil {
		t.Fatalf("ParseConfig custom: %v", err)
	}
	if custom.Runtime.SessionIdleTTL != 90*time.Second || custom.Runtime.MaxConcurrentRuns != 8 {
		t.Fatalf("unexpected custom runtime config: ttl=%s max_concurrent=%d", custom.Runtime.SessionIdleTTL, custom.Runtime.MaxConcurrentRuns)
	}
}

func TestStorageConfigurationDefaults(t *testing.T) {
	data := fixtureConfigYAML(t)
	source := string(data)
	start := strings.Index(source, "storage:")
	end := strings.Index(source[start:], "auth:") + start
	source = source[:start] + source[end:]
	config, err := ParseConfig([]byte(source))
	if err != nil {
		t.Fatal(err)
	}
	if config.Storage.MaxObjectBytes != 2<<20 || config.Storage.MaxWorkspaceBytes != 128<<20 {
		t.Fatal("unexpected snapshot limits")
	}
	if err = validateServiceConfig([]byte(strings.Replace(string(data), "max_object_bytes: 2097152", "max_object_bytes: -1", 1))); err == nil {
		t.Fatal("negative storage limit accepted")
	}
	if err = validateServiceConfig([]byte(strings.Replace(string(data), "max_workspace_bytes: 134217728", "max_workspace_bytes: 536870912", 1))); err != nil {
		t.Fatal("workspace budget was capped by the content object limit:", err)
	}
}

func TestLANConfiguration(t *testing.T) {
	base := fixtureConfig(t)
	v6 := netip.MustParseAddr("fd00::12")
	v4 := netip.MustParseAddr("192.168.1.20")
	for _, entry := range []struct {
		name      string
		requested netip.Addr
		port      uint16
		listen    string
		publicURL string
	}{
		{"automatic", netip.Addr{}, 8080, "192.168.1.20:8080", "http://192.168.1.20:8080"},
		{"explicit IPv6", v6, 8443, "[fd00::12]:8443", "http://[fd00::12]:8443"},
		{"default HTTP port", v4, 80, "192.168.1.20:80", "http://192.168.1.20"},
	} {
		t.Run(entry.name, func(t *testing.T) {
			c := base
			c.Auth.CookieSecure = true
			if err := c.configureLAN([]netip.Addr{v6, v4}, entry.requested, entry.port); err != nil {
				t.Fatal(err)
			}
			if c.HTTP.Listen != entry.listen || c.HTTP.PublicURL != entry.publicURL || c.Auth.CookieSecure {
				t.Fatalf("wrong LAN settings: %q, %q, secure=%v", c.HTTP.Listen, c.HTTP.PublicURL, c.Auth.CookieSecure)
			}
			if err := c.ValidateService(); err != nil {
				t.Fatal(err)
			}
			if c.lanLoopback != "127.0.0.1:"+strconv.Itoa(int(entry.port)) {
				t.Fatalf("wrong local listener: %q", c.lanLoopback)
			}
			c.lanLoopback = ""
			if err := c.ValidateService(); err == nil {
				t.Fatal("plain HTTP on a private address was accepted without LAN mode")
			}
		})
	}
	if err := base.configureLAN([]netip.Addr{v4}, netip.MustParseAddr("192.168.1.21"), 8080); err == nil {
		t.Fatal("unassigned address was accepted")
	}
	if err := base.configureLAN(nil, netip.Addr{}, 8080); err == nil {
		t.Fatal("accepted LAN mode without a private address")
	}
	for _, ip := range []string{"127.0.0.1", "0.0.0.0", "203.0.113.10", "example.com"} {
		if err := base.EnableLAN(ip, 8080); err == nil {
			t.Fatalf("accepted invalid LAN address %q", ip)
		}
	}
	for _, port := range []int{0, 65536} {
		if err := base.EnableLAN("", port); err == nil {
			t.Fatalf("accepted invalid LAN port %d", port)
		}
	}
}

func TestLinuxSandboxConfigValidation(t *testing.T) {
	base := fixtureConfig(t)
	for _, valid := range []string{"", "auto", "bwrap", "none"} {
		c := base
		c.Tools.Command.LinuxSandbox = valid
		if err := c.ValidateService(); err != nil {
			t.Fatalf("rejected valid linux_sandbox %q: %v", valid, err)
		}
	}
	c := base
	c.Tools.Command.LinuxSandbox = "invalid"
	if err := c.ValidateService(); err == nil {
		t.Fatal("accepted invalid linux_sandbox mode")
	}
}

func TestSubagentConfigValidation(t *testing.T) {
	data := fixtureConfigYAML(t)
	base, err := ParseConfig(data)
	if err != nil {
		t.Fatal(err)
	}
	if base.Runtime.Subagent.MaxDepth != 1 {
		t.Fatalf("default max_depth = %d, want 1", base.Runtime.Subagent.MaxDepth)
	}
	if base.Runtime.Subagent.MaxSummaryTokens != 4000 {
		t.Fatalf("default max_summary_tokens = %d, want 4000", base.Runtime.Subagent.MaxSummaryTokens)
	}
	omitted := strings.Replace(string(data), "  subagent:\n    max_depth: 1\n    max_summary_tokens: 4000\n", "", 1)
	parsed, err := ParseConfig([]byte(omitted))
	if err != nil || parsed.Runtime.Subagent.MaxDepth != 1 || parsed.Runtime.Subagent.MaxSummaryTokens != 4000 {
		t.Fatalf("omitted subagent config = %+v, err = %v", parsed.Runtime.Subagent, err)
	}
	for _, valid := range []int{1, 2, 5} {
		c := base
		c.Runtime.Subagent.MaxDepth = valid
		if err := c.ValidateService(); err != nil {
			t.Fatalf("rejected valid max_depth %d: %v", valid, err)
		}
	}
	for _, invalid := range []int{-1, 0, 6} {
		c := base
		c.Runtime.Subagent.MaxDepth = invalid
		if err := c.ValidateService(); err == nil {
			t.Fatalf("accepted invalid max_depth %d", invalid)
		}
	}
	for _, valid := range []int{256, 4000, 16000, 65536} {
		c := base
		c.Runtime.Subagent.MaxSummaryTokens = valid
		if err := c.ValidateService(); err != nil {
			t.Fatalf("rejected valid max_summary_tokens %d: %v", valid, err)
		}
	}
	for _, invalid := range []int{-1, 0, 255, 65537} {
		c := base
		c.Runtime.Subagent.MaxSummaryTokens = invalid
		if err := c.ValidateService(); err == nil {
			t.Fatalf("accepted invalid max_summary_tokens %d", invalid)
		}
	}
}

func TestToolOutputConfiguration(t *testing.T) {
	data := fixtureConfigYAML(t)
	base, err := ParseConfig(data)
	if err != nil {
		t.Fatal(err)
	}
	if base.Tools.Output.ContextExcerptBytes != 16384 ||
		base.Tools.Output.InlineBytes != 12288 ||
		base.Tools.Output.StderrReserveBytes != 4096 ||
		base.Tools.Output.MaxSpillBytes != 16<<20 ||
		base.Tools.Output.CacheTTL != 24*time.Hour {
		t.Fatalf("unexpected default tools.output: %+v", base.Tools.Output)
	}
	// Omitting tools.output section uses defaults cleanly.
	idx := strings.Index(string(data), "  output:\n")
	if idx < 0 {
		t.Fatal("expected tools.output in mass.example.yaml")
	}
	parsed, err := ParseConfig(data[:idx])
	if err != nil || parsed.Tools.Output != base.Tools.Output {
		t.Fatalf("omitted tools.output = %+v, want %+v, err = %v", parsed.Tools.Output, base.Tools.Output, err)
	}
	// Invalid relationships are rejected.
	cases := []struct {
		name string
		mut  func(*Config)
	}{
		{"excerpt_too_small", func(c *Config) { c.Tools.Output.ContextExcerptBytes = 2048 }},
		{"inline_exceeds_excerpt", func(c *Config) { c.Tools.Output.InlineBytes = c.Tools.Output.ContextExcerptBytes + 1 }},
		{"inline_too_small", func(c *Config) { c.Tools.Output.InlineBytes = 512 }},
		{"stderr_exceeds_inline", func(c *Config) { c.Tools.Output.StderrReserveBytes = c.Tools.Output.InlineBytes + 1 }},
		{"stderr_negative", func(c *Config) { c.Tools.Output.StderrReserveBytes = -1 }},
		{"max_spill_below_inline", func(c *Config) { c.Tools.Output.MaxSpillBytes = int64(c.Tools.Output.InlineBytes - 1) }},
		{"max_spill_above_limit", func(c *Config) { c.Tools.Output.MaxSpillBytes = (256 << 20) + 1 }},
		{"nonpositive_ttl", func(c *Config) { c.Tools.Output.CacheTTL = 0 }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := base
			tc.mut(&c)
			if err := c.ValidateService(); err == nil {
				t.Fatalf("expected validation error for %s", tc.name)
			}
		})
	}
}

func TestGatesConfigurationParsing(t *testing.T) {
	// Omitted runtime.gates.enabled leaves pointer nil (default true at runtime).
	c1, err := ParseConfig([]byte("runtime:\n  workspace_temp_root: /tmp/w\n"))
	if err != nil {
		t.Fatalf("parse omitted gates config: %v", err)
	}
	if c1.Runtime.Gates.Enabled != nil {
		t.Fatalf("expected nil Runtime.Gates.Enabled when omitted, got %v", *c1.Runtime.Gates.Enabled)
	}

	// Explicit false parses cleanly.
	c2, err := ParseConfig([]byte("runtime:\n  gates:\n    enabled: false\n"))
	if err != nil {
		t.Fatalf("parse gates.enabled=false: %v", err)
	}
	if c2.Runtime.Gates.Enabled == nil || *c2.Runtime.Gates.Enabled {
		t.Fatalf("expected Runtime.Gates.Enabled=false, got %v", c2.Runtime.Gates.Enabled)
	}

	// Unknown extra gate fields are rejected (mass.yaml exposes only runtime.gates.enabled).
	if _, err := ParseConfig([]byte("runtime:\n  gates:\n    enabled: true\n    max_output_tokens: 100000\n")); err == nil {
		t.Fatal("expected unknown runtime.gates field to be rejected")
	}
}

func TestReasoningPolicyConfiguration(t *testing.T) {
	data := fixtureConfigYAML(t)
	base, err := ParseConfig(data)
	if err != nil {
		t.Fatal(err)
	}
	if base.Runtime.Context.ReasoningPolicy != "cross_turn_strip" {
		t.Fatalf("default reasoning_policy = %q, want cross_turn_strip", base.Runtime.Context.ReasoningPolicy)
	}
	// Omitting reasoning_policy defaults to cross_turn_strip.
	omitted, err := ParseConfig([]byte("runtime:\n  context:\n    emergency_target_percent: 80\n"))
	if err != nil || omitted.Runtime.Context.ReasoningPolicy != "cross_turn_strip" {
		t.Fatalf("omitted reasoning_policy = %q, err = %v", omitted.Runtime.Context.ReasoningPolicy, err)
	}
	// Explicit preserve_all (with case/whitespace normalization) passes validation.
	for _, valid := range []string{"cross_turn_strip", "preserve_all", " PRESERVE_ALL "} {
		raw := strings.Replace(string(data), `reasoning_policy: "cross_turn_strip"`, `reasoning_policy: "`+valid+`"`, 1)
		if err := validateServiceConfig([]byte(raw)); err != nil {
			t.Fatalf("rejected valid reasoning_policy %q: %v", valid, err)
		}
	}
	// Invalid policy value is rejected.
	invalid := strings.Replace(string(data), `reasoning_policy: "cross_turn_strip"`, `reasoning_policy: "strip_all"`, 1)
	if err := validateServiceConfig([]byte(invalid)); err == nil {
		t.Fatal("accepted invalid runtime.context.reasoning_policy")
	}
}

func TestMaxToolImagesConfiguration(t *testing.T) {
	data := fixtureConfigYAML(t)
	base, err := ParseConfig(data)
	if err != nil {
		t.Fatal(err)
	}
	if base.Runtime.Context.MaxToolImages != 0 {
		t.Fatalf("default max_tool_images = %d, want 0 (disabled)", base.Runtime.Context.MaxToolImages)
	}

	// Omitting max_tool_images defaults to 0 (disabled).
	omitted, err := ParseConfig([]byte("runtime:\n  context:\n    emergency_target_percent: 80\n"))
	if err != nil || omitted.Runtime.Context.MaxToolImages != 0 {
		t.Fatalf("omitted max_tool_images = %d, err = %v", omitted.Runtime.Context.MaxToolImages, err)
	}

	// Positive max_tool_images passes validation.
	enabled := strings.Replace(string(data), "max_tool_images: 0", "max_tool_images: 10", 1)
	if err := validateServiceConfig([]byte(enabled)); err != nil {
		t.Fatalf("rejected valid max_tool_images=10: %v", err)
	}

	// Negative max_tool_images is rejected.
	invalid := strings.Replace(string(data), "max_tool_images: 0", "max_tool_images: -1", 1)
	if err := validateServiceConfig([]byte(invalid)); err == nil {
		t.Fatal("accepted negative runtime.context.max_tool_images")
	}
}

func TestTOSConfiguration(t *testing.T) {
	base := fixtureConfig(t)
	if base.TOS.MaxRetries != 2 ||
		base.TOS.SocketTimeout != 30*time.Second ||
		base.TOS.UploadTimeout != 2*time.Minute ||
		base.TOS.MultipartThreshold != 16<<20 ||
		base.TOS.MultipartPartSize != 8<<20 ||
		base.TOS.MultipartConcurrency != 3 {
		t.Fatalf("unexpected default tos config: %+v", base.TOS)
	}

	// Omitting the new optional TOS tuning fields falls back to defaults.
	minimal, err := ParseConfig([]byte("tos:\n  prefix: mass/\n"))
	if err != nil {
		t.Fatalf("parse minimal tos config: %v", err)
	}
	if minimal.TOS.MaxRetries != base.TOS.MaxRetries ||
		minimal.TOS.SocketTimeout != base.TOS.SocketTimeout ||
		minimal.TOS.UploadTimeout != base.TOS.UploadTimeout ||
		minimal.TOS.MultipartThreshold != base.TOS.MultipartThreshold ||
		minimal.TOS.MultipartPartSize != base.TOS.MultipartPartSize ||
		minimal.TOS.MultipartConcurrency != base.TOS.MultipartConcurrency {
		t.Fatalf("omitted tos defaults = %+v, want %+v", minimal.TOS, base.TOS)
	}

	// Explicit max_retries: 0 is preserved rather than overwritten by default 2.
	zeroRetry, err := ParseConfig([]byte("tos:\n  max_retries: 0\n"))
	if err != nil || zeroRetry.TOS.MaxRetries != 0 {
		t.Fatalf("explicit max_retries=0 got %d, err=%v", zeroRetry.TOS.MaxRetries, err)
	}

	invalid := []struct {
		name string
		mut  func(*Config)
	}{
		{"negative_retries", func(c *Config) { c.TOS.MaxRetries = -1 }},
		{"too_many_retries", func(c *Config) { c.TOS.MaxRetries = 4 }},
		{"zero_socket_timeout", func(c *Config) { c.TOS.SocketTimeout = 0 }},
		{"zero_upload_timeout", func(c *Config) { c.TOS.UploadTimeout = 0 }},
		{"part_size_too_small", func(c *Config) { c.TOS.MultipartPartSize = (5 << 20) - 1 }},
		{"part_size_too_large", func(c *Config) { c.TOS.MultipartPartSize = (128 << 20) + 1 }},
		{"threshold_below_part_size", func(c *Config) { c.TOS.MultipartThreshold = c.TOS.MultipartPartSize - 1 }},
		{"concurrency_too_low", func(c *Config) { c.TOS.MultipartConcurrency = 0 }},
		{"concurrency_too_high", func(c *Config) { c.TOS.MultipartConcurrency = 9 }},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			c := base
			tc.mut(&c)
			if err := c.ValidateService(); err == nil {
				t.Fatalf("expected validation error for %s", tc.name)
			}
		})
	}
}

func TestNotificationsEmailConfigValidation(t *testing.T) {
	base := fixtureConfig(t)
	if base.Notifications.Email.Enable {
		t.Fatal("expected notifications.email.enable to default to false")
	}
	// Disabled email notifications skip SMTP validation even with empty fields.
	disabled := base
	disabled.Notifications.Email.Enable = false
	disabled.Notifications.Email.SMTPHost = ""
	disabled.Notifications.Email.SMTPPort = 0
	disabled.Notifications.Email.SMTPEmail = ""
	disabled.Notifications.Email.SMTPPassword = ""
	if err := disabled.ValidateService(); err != nil {
		t.Fatalf("disabled email notifications should pass validation: %v", err)
	}

	valid := base
	valid.Notifications.Email.Enable = true
	valid.Notifications.Email.SMTPHost = "smtp.exmail.qq.com"
	valid.Notifications.Email.SMTPPort = 465
	valid.Notifications.Email.SMTPEmail = "noreply@afinn.cn"
	valid.Notifications.Email.SMTPPassword = "super-secret-smtp-password"
	if err := valid.ValidateService(); err != nil {
		t.Fatalf("valid enabled email notifications rejected: %v", err)
	}

	for _, tc := range []struct {
		name string
		mut  func(*Config)
	}{
		{"empty_host", func(c *Config) { c.Notifications.Email.SMTPHost = "" }},
		{"host_with_space", func(c *Config) { c.Notifications.Email.SMTPHost = "smtp.exmail.qq.com bad" }},
		{"port_zero", func(c *Config) { c.Notifications.Email.SMTPPort = 0 }},
		{"port_too_high", func(c *Config) { c.Notifications.Email.SMTPPort = 65536 }},
		{"invalid_email", func(c *Config) { c.Notifications.Email.SMTPEmail = "not-an-email" }},
		{"empty_password", func(c *Config) { c.Notifications.Email.SMTPPassword = "   " }},
		{"newline_password", func(c *Config) { c.Notifications.Email.SMTPPassword = "secret\nline" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := valid
			tc.mut(&c)
			err := c.ValidateService()
			if err == nil {
				t.Fatalf("expected error for %s", tc.name)
			}
			if strings.Contains(err.Error(), "secret") {
				t.Fatalf("error disclosed secret: %v", err)
			}
		})
	}
}

func TestKnowledgeQuotaConfiguration(t *testing.T) {
	data := fixtureConfigYAML(t)
	base, err := ParseConfig(data)
	if err != nil {
		t.Fatal(err)
	}
	if base.Runtime.Knowledge.MemoryMaxBytes != 8192 || base.Runtime.Knowledge.KnowledgeMaxBytes != 32768 {
		t.Fatalf("unexpected default runtime.knowledge: %+v", base.Runtime.Knowledge)
	}
	if err := base.ValidateService(); err != nil {
		t.Fatalf("base config validation failed: %v", err)
	}
	// Omitting runtime.knowledge preserves defaults.
	omitted := strings.Replace(string(data), "  knowledge:\n    memory_max_bytes: 8192 # Max size of $MASS_KNOWLEDGE_DIR/MEMORY.md (default 8 KiB; 1024..65536).\n    knowledge_max_bytes: 32768 # Max size of $MASS_KNOWLEDGE_DIR/KNOWLEDGE.md (default 32 KiB; 4096..1048576).\n", "", 1)
	parsed, err := ParseConfig([]byte(omitted))
	if err != nil || parsed.Runtime.Knowledge.MemoryMaxBytes != 8192 || parsed.Runtime.Knowledge.KnowledgeMaxBytes != 32768 {
		t.Fatalf("omitted runtime.knowledge = %+v, err = %v", parsed.Runtime.Knowledge, err)
	}
	for _, tc := range []struct {
		name string
		mut  func(*Config)
		ok   bool
	}{
		{"custom_valid", func(c *Config) {
			c.Runtime.Knowledge.MemoryMaxBytes = 16384
			c.Runtime.Knowledge.KnowledgeMaxBytes = 65536
		}, true},
		{"memory_too_small", func(c *Config) { c.Runtime.Knowledge.MemoryMaxBytes = 512 }, false},
		{"memory_too_large", func(c *Config) { c.Runtime.Knowledge.MemoryMaxBytes = 128 << 10 }, false},
		{"knowledge_too_small", func(c *Config) { c.Runtime.Knowledge.KnowledgeMaxBytes = 2048 }, false},
		{"knowledge_too_large", func(c *Config) { c.Runtime.Knowledge.KnowledgeMaxBytes = (1 << 20) + 1 }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := base
			tc.mut(&c)
			err := c.ValidateService()
			if tc.ok && err != nil {
				t.Fatalf("rejected valid config %s: %v", tc.name, err)
			}
			if !tc.ok && err == nil {
				t.Fatalf("accepted invalid config %s", tc.name)
			}
		})
	}
}
