package bootstrap

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/imalimin/mass/internal/adapter/tos"
	"github.com/imalimin/mass/internal/app/catalog"
	"github.com/imalimin/mass/internal/app/identity"
	"github.com/imalimin/mass/internal/domain/run"
	"github.com/imalimin/mass/internal/domain/storage"
	"github.com/imalimin/mass/pkg/harness/provider/ark"
	"go.yaml.in/yaml/v4"
)

// Config is the single deployment configuration tree. It must never be serialized to clients.
type Config struct {
	lanLoopback string
	configDir   string

	HTTP struct {
		Listen          string        `yaml:"listen"`
		PublicURL       string        `yaml:"public_url"`
		ShutdownTimeout time.Duration `yaml:"shutdown_timeout"`
	} `yaml:"http"`
	Database struct {
		DSN          string `yaml:"dsn"`
		MigrationDSN string `yaml:"migration_dsn"`
	} `yaml:"database"`
	TOS struct {
		Endpoint             string        `yaml:"endpoint"`
		Region               string        `yaml:"region"`
		Bucket               string        `yaml:"bucket"`
		Prefix               string        `yaml:"prefix"`
		AccessKey            string        `yaml:"access_key"`
		SecretKey            string        `yaml:"secret_key"`
		MaxRetries           int           `yaml:"max_retries"`
		SocketTimeout        time.Duration `yaml:"socket_timeout"`
		UploadTimeout        time.Duration `yaml:"upload_timeout"`
		MultipartThreshold   int64         `yaml:"multipart_threshold"`
		MultipartPartSize    int64         `yaml:"multipart_part_size"`
		MultipartConcurrency int           `yaml:"multipart_concurrency"`
	} `yaml:"tos"`
	Storage struct {
		MaxObjectBytes    int64 `yaml:"max_object_bytes"`
		MaxWorkspaceBytes int64 `yaml:"max_workspace_bytes"`
	} `yaml:"storage"`
	Auth struct {
		SessionTTL   time.Duration `yaml:"session_ttl"`
		CookieSecure bool          `yaml:"cookie_secure"`
	} `yaml:"auth"`
	LLM struct {
		MaxAttempts int           `yaml:"max_attempts"`
		Timeout     time.Duration `yaml:"timeout"`
		Framework   string        `yaml:"framework"`
		Provider    string        `yaml:"provider"`
	} `yaml:"llm"`
	Secrets struct {
		MasterKey string `yaml:"master_key"`
	} `yaml:"secrets"`
	Runtime struct {
		WorkspaceTempRoot string        `yaml:"workspace_temp_root"`
		SnapshotTimeout   time.Duration `yaml:"snapshot_timeout"`
		SessionIdleTTL    time.Duration `yaml:"session_idle_ttl"`
		MaxConcurrentRuns int           `yaml:"max_concurrent_runs"`
		Context           struct {
			EmergencyTargetPercent int    `yaml:"emergency_target_percent"`
			ReasoningPolicy        string `yaml:"reasoning_policy"`
			MaxToolImages          int    `yaml:"max_tool_images"`
		} `yaml:"context"`
		Knowledge struct {
			MemoryMaxBytes    int64 `yaml:"memory_max_bytes"`
			KnowledgeMaxBytes int64 `yaml:"knowledge_max_bytes"`
		} `yaml:"knowledge"`
		Subagent struct {
			MaxDepth         int `yaml:"max_depth"`
			MaxSummaryTokens int `yaml:"max_summary_tokens"`
		} `yaml:"subagent"`
		Gates struct {
			Enabled *bool `yaml:"enabled"`
		} `yaml:"gates"`
	} `yaml:"runtime"`
	Creativity struct {
		AgentID          string `yaml:"agent_id"`
		AgentWorkspaceID string `yaml:"agent_workspace_id"`
	} `yaml:"creativity"`
	Web struct {
		ICPNumber string `yaml:"icp_number"`
	} `yaml:"web"`
	Skills struct {
		BuiltinManifest string `yaml:"builtin_manifest"`
	} `yaml:"skills"`
	Notifications struct {
		Email struct {
			Enable       bool   `yaml:"enable"`
			SMTPHost     string `yaml:"smtp_host"`
			SMTPPort     int    `yaml:"smtp_port"`
			SMTPEmail    string `yaml:"smtp_email"`
			SMTPPassword string `yaml:"smtp_password"`
		} `yaml:"email"`
	} `yaml:"notifications"`
	Tools struct {
		Code struct {
			Timeout             time.Duration `yaml:"timeout"`
			MaxConcurrent       int           `yaml:"max_concurrent"`
			MaxSourceBytes      int           `yaml:"max_source_bytes"`
			MaxInputBytes       int           `yaml:"max_input_bytes"`
			MaxOutputBytes      int           `yaml:"max_output_bytes"`
			MaxLogBytes         int           `yaml:"max_log_bytes"`
			MaxFileOperations   int           `yaml:"max_file_operations"`
			MaxNetworkRequests  int           `yaml:"max_network_requests"`
			MaxNetworkBodyBytes int           `yaml:"max_network_body_bytes"`
		} `yaml:"code"`
		Command struct {
			LinuxSandbox string `yaml:"linux_sandbox"`
			AndroidVM    struct {
				NativeLibDir string        `yaml:"native_lib_dir"`
				VMDir        string        `yaml:"vm_dir"`
				MemoryMB     int           `yaml:"memory_mb"`
				IdleTimeout  time.Duration `yaml:"idle_timeout"`
			} `yaml:"android_vm"`
		} `yaml:"command"`
		Output struct {
			ContextExcerptBytes int           `yaml:"context_excerpt_bytes"`
			InlineBytes         int           `yaml:"inline_bytes"`
			StderrReserveBytes  int           `yaml:"stderr_reserve_bytes"`
			MaxSpillBytes       int64         `yaml:"max_spill_bytes"`
			CacheTTL            time.Duration `yaml:"cache_ttl"`
		} `yaml:"output"`
		Web struct {
			BaseURL          string        `yaml:"base_url"`
			SearchTimeout    time.Duration `yaml:"search_timeout"`
			FetchTimeout     time.Duration `yaml:"fetch_timeout"`
			MaxRetries       int           `yaml:"max_retries"`
			MaxResponseBytes int64         `yaml:"max_response_bytes"`
		} `yaml:"web"`
	} `yaml:"tools"`
	Android struct {
		OpenAPIToken  string `yaml:"openapi_token"`
		SpaceID       string `yaml:"space_id"`
		AgentID       string `yaml:"agent_id"`
		Port          int    `yaml:"port"`
		RemoteBaseURL string `yaml:"remote_base_url"`
	} `yaml:"android"`
}

func LoadConfig(path string) (Config, error) {
	f, err := os.Open(path)
	if err != nil {
		return Config{}, fmt.Errorf("open configuration: %w", err)
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, (1<<20)+1))
	if err != nil {
		return Config{}, errors.New("read configuration failed")
	}
	if len(data) > 1<<20 {
		return Config{}, errors.New("configuration exceeds 1 MiB")
	}
	c, err := ParseConfig(data)
	if err != nil {
		return c, err
	}
	if abs, absErr := filepath.Abs(path); absErr == nil {
		c.configDir = filepath.Dir(abs)
	} else {
		c.configDir = filepath.Dir(path)
	}
	return c, nil
}

// ResolveBuiltinManifestPath returns the cleaned path to the configured built-in
// Skills manifest, resolving relative paths against the configuration file's directory.
func (c Config) ResolveBuiltinManifestPath() string {
	raw := strings.TrimSpace(c.Skills.BuiltinManifest)
	if raw == "" {
		return ""
	}
	if filepath.IsAbs(raw) {
		return filepath.Clean(raw)
	}
	if c.configDir != "" {
		return filepath.Clean(filepath.Join(c.configDir, raw))
	}
	return filepath.Clean(raw)
}

func ParseConfig(data []byte) (Config, error) {
	var c Config
	c.TOS.MaxRetries = tos.DefaultMaxRetries
	c.TOS.SocketTimeout = tos.DefaultSocketTimeout
	c.TOS.UploadTimeout = tos.DefaultUploadTimeout
	c.TOS.MultipartThreshold = tos.DefaultMultipartThreshold
	c.TOS.MultipartPartSize = tos.DefaultMultipartPartSize
	c.TOS.MultipartConcurrency = tos.DefaultMultipartConcurrency
	c.LLM.Timeout = ark.DefaultTimeout
	c.Runtime.SessionIdleTTL = 2 * time.Minute
	c.Runtime.MaxConcurrentRuns = 16
	c.Runtime.Context.EmergencyTargetPercent = run.DefaultEmergencyTargetPercent
	c.Runtime.Context.ReasoningPolicy = run.DefaultReasoningPolicy
	c.Runtime.Context.MaxToolImages = run.DefaultMaxToolImages
	c.Runtime.Knowledge.MemoryMaxBytes = run.MaxCoreMemoryBytes
	c.Runtime.Knowledge.KnowledgeMaxBytes = run.DefaultKnowledgeFileBytes
	c.Runtime.Subagent.MaxDepth = 1
	c.Runtime.Subagent.MaxSummaryTokens = run.DefaultSubagentMaxSummaryTokens
	c.Tools.Output.ContextExcerptBytes = run.DefaultToolContextExcerptBytes
	c.Tools.Output.InlineBytes = run.DefaultToolInlineBytes
	c.Tools.Output.StderrReserveBytes = run.DefaultToolStderrReserveBytes
	c.Tools.Output.MaxSpillBytes = run.DefaultToolMaxSpillBytes
	c.Tools.Output.CacheTTL = run.DefaultToolCacheTTL
	c.Tools.Web.BaseURL = "https://api.deepseek.com"
	c.Tools.Web.SearchTimeout = 30 * time.Second
	c.Tools.Web.FetchTimeout = 60 * time.Second
	c.Tools.Web.MaxRetries = 2
	c.Tools.Web.MaxResponseBytes = 8 << 20
	if len(data) > 1<<20 {
		return c, errors.New("configuration exceeds 1 MiB")
	}
	// Inspect structure before decoding. Aliases can hide unbounded expansion;
	// source values are never included in parse errors (they may be secrets).
	var tree yaml.Node
	d := yaml.NewDecoder(bytes.NewReader(data))
	if err := d.Decode(&tree); err != nil {
		return c, errors.New("invalid YAML configuration")
	}
	if err := validateNode(&tree, 0); err != nil {
		return c, err
	}
	var extra yaml.Node
	if err := d.Decode(&extra); err != io.EOF {
		return c, errors.New("exactly one YAML document is required")
	}
	d = yaml.NewDecoder(bytes.NewReader(data))
	d.KnownFields(true)
	if err := d.Decode(&c); err != nil {
		return c, errors.New("invalid configuration fields or types")
	}
	if c.Storage.MaxObjectBytes == 0 {
		c.Storage.MaxObjectBytes = 2 << 20
	}
	if c.Storage.MaxWorkspaceBytes == 0 {
		c.Storage.MaxWorkspaceBytes = 128 << 20
	}
	c.Runtime.Context.ReasoningPolicy = strings.ToLower(strings.TrimSpace(c.Runtime.Context.ReasoningPolicy))
	if c.Runtime.Context.ReasoningPolicy == "" {
		c.Runtime.Context.ReasoningPolicy = run.DefaultReasoningPolicy
	}
	return c, nil
}

func validateNode(n *yaml.Node, depth int) error {
	if depth > 20 || n.Kind == yaml.AliasNode {
		return errors.New("configuration nesting/alias is not allowed")
	}
	for _, child := range n.Content {
		if err := validateNode(child, depth+1); err != nil {
			return err
		}
	}
	return nil
}

func (c Config) ValidateService() error {
	if _, _, err := net.SplitHostPort(c.HTTP.Listen); err != nil {
		return errors.New("http.listen must be host:port")
	}
	u, err := url.Parse(c.HTTP.PublicURL)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return errors.New("http.public_url must be an HTTP(S) origin")
	}
	if c.lanLoopback == "" && !c.Auth.CookieSecure && u.Hostname() != "localhost" && !isLoopback(u.Hostname()) {
		return errors.New("insecure cookies require a loopback public_url")
	}
	if c.Auth.CookieSecure && u.Scheme != "https" {
		return errors.New("secure cookies require HTTPS public_url")
	}
	if c.HTTP.ShutdownTimeout <= 0 || c.Auth.SessionTTL < time.Second || c.Runtime.SnapshotTimeout <= 0 {
		return errors.New("timeouts must be positive")
	}
	if c.Runtime.SessionIdleTTL <= 0 {
		return errors.New("runtime.session_idle_ttl must be positive")
	}
	if c.Runtime.MaxConcurrentRuns < 1 || c.Runtime.MaxConcurrentRuns > 1024 {
		return errors.New("runtime.max_concurrent_runs must be between 1 and 1024")
	}
	if !filepath.IsAbs(c.Runtime.WorkspaceTempRoot) || filepath.Clean(c.Runtime.WorkspaceTempRoot) == string(filepath.Separator) {
		return errors.New("workspace_temp_root must be an absolute dedicated directory")
	}
	if c.Runtime.Context.EmergencyTargetPercent < 10 || c.Runtime.Context.EmergencyTargetPercent > 95 {
		return errors.New("runtime.context.emergency_target_percent must be between 10 and 95")
	}
	if c.Runtime.Context.ReasoningPolicy != run.ReasoningPolicyCrossTurnStrip && c.Runtime.Context.ReasoningPolicy != run.ReasoningPolicyPreserveAll {
		return errors.New("runtime.context.reasoning_policy must be cross_turn_strip or preserve_all")
	}
	if c.Runtime.Context.MaxToolImages < 0 {
		return errors.New("runtime.context.max_tool_images must be >= 0")
	}
	if c.Runtime.Knowledge.MemoryMaxBytes < run.MinCoreMemoryBytes || c.Runtime.Knowledge.MemoryMaxBytes > run.MaxConfigurableCoreMemoryBytes {
		return errors.New("runtime.knowledge.memory_max_bytes must be between 1024 and 65536")
	}
	if c.Runtime.Knowledge.KnowledgeMaxBytes < run.MinKnowledgeFileBytes || c.Runtime.Knowledge.KnowledgeMaxBytes > run.MaxKnowledgeFileBytes {
		return errors.New("runtime.knowledge.knowledge_max_bytes must be between 4096 and 1048576")
	}
	if c.Runtime.Subagent.MaxDepth < 1 || c.Runtime.Subagent.MaxDepth > 5 {
		return errors.New("runtime.subagent.max_depth must be between 1 and 5")
	}
	if c.Runtime.Subagent.MaxSummaryTokens < 256 || c.Runtime.Subagent.MaxSummaryTokens > 65536 {
		return errors.New("runtime.subagent.max_summary_tokens must be between 256 and 65536")
	}
	if c.LLM.MaxAttempts < 0 || c.LLM.MaxAttempts > 3 {
		return errors.New("llm.max_attempts must be between 1 and 3 (0 uses 1)")
	}
	if c.LLM.Timeout <= 0 {
		return errors.New("llm.timeout must be positive")
	}
	if c.LLM.Framework != "eino" || c.LLM.Provider != "ark" {
		return errors.New("only the verified eino/ark provider is supported")
	}
	if c.TOS.Prefix == "" || strings.HasPrefix(c.TOS.Prefix, "/") || strings.Contains(c.TOS.Prefix, "..") {
		return errors.New("tos.prefix must be a relative object prefix")
	}
	if c.TOS.MaxRetries < 0 || c.TOS.MaxRetries > 3 {
		return errors.New("tos.max_retries must be between 0 and 3")
	}
	if c.TOS.SocketTimeout <= 0 || c.TOS.UploadTimeout <= 0 {
		return errors.New("tos timeouts must be positive")
	}
	if c.TOS.MultipartPartSize < tos.MinMultipartPartSize || c.TOS.MultipartPartSize > tos.MaxMultipartPartSize {
		return errors.New("tos.multipart_part_size must be between 5 MiB and 128 MiB")
	}
	if c.TOS.MultipartThreshold < c.TOS.MultipartPartSize {
		return errors.New("tos.multipart_threshold must be at least tos.multipart_part_size")
	}
	if c.TOS.MultipartConcurrency < 1 || c.TOS.MultipartConcurrency > 8 {
		return errors.New("tos.multipart_concurrency must be between 1 and 8")
	}
	if c.Storage.MaxObjectBytes < 1 || c.Storage.MaxObjectBytes > c.Storage.MaxWorkspaceBytes {
		return errors.New("invalid storage limits")
	}
	code := c.Tools.Code
	if code.Timeout <= 0 || code.MaxConcurrent < 1 || code.MaxSourceBytes < 1 || code.MaxInputBytes < 1 || code.MaxOutputBytes < 1 || code.MaxLogBytes < 1 || code.MaxFileOperations < 1 || code.MaxNetworkRequests < 1 || code.MaxNetworkBodyBytes < 1 {
		return errors.New("tools.code limits must be positive")
	}
	if mode := strings.ToLower(strings.TrimSpace(c.Tools.Command.LinuxSandbox)); mode != "" && mode != "auto" && mode != "bwrap" && mode != "none" {
		return errors.New("tools.command.linux_sandbox must be auto, bwrap, or none")
	}
	out := c.Tools.Output
	if out.ContextExcerptBytes < 4096 || out.ContextExcerptBytes > 1<<20 {
		return errors.New("tools.output.context_excerpt_bytes must be between 4096 and 1048576")
	}
	if out.InlineBytes < 1024 || out.InlineBytes > out.ContextExcerptBytes {
		return errors.New("tools.output.inline_bytes must be between 1024 and tools.output.context_excerpt_bytes")
	}
	if out.StderrReserveBytes < 0 || out.StderrReserveBytes > out.InlineBytes {
		return errors.New("tools.output.stderr_reserve_bytes must be between 0 and tools.output.inline_bytes")
	}
	if out.MaxSpillBytes < int64(out.InlineBytes) || out.MaxSpillBytes > storage.MaxContentObjectBytes {
		return errors.New("tools.output.max_spill_bytes must be between tools.output.inline_bytes and 268435456")
	}
	if out.CacheTTL <= 0 {
		return errors.New("tools.output.cache_ttl must be positive")
	}
	webCfg := c.Tools.Web
	if webCfg.BaseURL != "" {
		wu, werr := url.Parse(webCfg.BaseURL)
		if werr != nil || wu.Host == "" || (wu.Scheme != "http" && wu.Scheme != "https") || wu.User != nil || wu.RawQuery != "" || wu.Fragment != "" {
			return errors.New("tools.web.base_url must be a valid HTTP(S) URL without credentials or query")
		}
	}
	if webCfg.SearchTimeout <= 0 || webCfg.FetchTimeout <= 0 {
		return errors.New("tools.web timeouts must be positive")
	}
	if webCfg.MaxRetries < 0 || webCfg.MaxRetries > 3 {
		return errors.New("tools.web.max_retries must be between 0 and 3")
	}
	if webCfg.MaxResponseBytes < 4096 || webCfg.MaxResponseBytes > storage.MaxContentObjectBytes {
		return errors.New("tools.web.max_response_bytes must be between 4096 and 268435456")
	}
	required := []struct{ field, value string }{
		{"database.dsn", c.Database.DSN},
		{"tos.endpoint", c.TOS.Endpoint},
		{"tos.region", c.TOS.Region},
		{"tos.bucket", c.TOS.Bucket},
		{"tos.access_key", c.TOS.AccessKey},
		{"tos.secret_key", c.TOS.SecretKey},
		{"secrets.master_key", c.Secrets.MasterKey},
	}
	for _, item := range required {
		if strings.TrimSpace(item.value) == "" {
			return fmt.Errorf("%s requires a nonempty value", item.field)
		}
	}
	key, err := base64.StdEncoding.DecodeString(strings.TrimSpace(c.Secrets.MasterKey))
	if err != nil || len(key) != 32 {
		return errors.New("secrets.master_key must be a base64 encoded 32-byte key")
	}
	if email := c.Notifications.Email; email.Enable {
		host := strings.TrimSpace(email.SMTPHost)
		if host == "" || host != email.SMTPHost || strings.ContainsAny(host, " \t\r\n\x00") {
			return errors.New("notifications.email.smtp_host must be a valid non-empty host")
		}
		if email.SMTPPort < 1 || email.SMTPPort > 65535 {
			return errors.New("notifications.email.smtp_port must be between 1 and 65535")
		}
		if _, err := identity.ValidEmail(email.SMTPEmail); err != nil {
			return errors.New("notifications.email.smtp_email must be a valid email address")
		}
		if strings.TrimSpace(email.SMTPPassword) == "" || strings.ContainsAny(email.SMTPPassword, "\r\n\x00") {
			return errors.New("notifications.email.smtp_password requires a nonempty value")
		}
	}
	if manifestPath := c.ResolveBuiltinManifestPath(); manifestPath != "" {
		if err := catalog.ValidateBuiltinManifest(manifestPath); err != nil {
			return fmt.Errorf("skills.builtin_manifest: %w", err)
		}
	}
	if c.Android.Port != 0 && (c.Android.Port < 1024 || c.Android.Port > 65535) {
		return errors.New("android.port must be between 1024 and 65535")
	}
	return nil
}

func isLoopback(host string) bool { ip := net.ParseIP(host); return ip != nil && ip.IsLoopback() }
