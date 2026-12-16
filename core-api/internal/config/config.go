package config

import (
	"log"
	"os"
	"path/filepath"
	"strconv"

	"gopkg.in/yaml.v3"
)

type ServerConfig struct {
	Port        string   `yaml:"port"`
	CORSOrigins []string `yaml:"cors_origins"`
	// GRPCPort is where Core API's gRPC server listens for Worker-initiated
	// calls (ReportProgress/ReportComplete/ReportFail/KeywordSearch) — see
	// .claude/memory/mynexus_grpc_migration.md. Separate from Port (the
	// browser-facing HTTP/SSE API), which is unaffected by this.
	// Worker finds this address via its own config.yaml's server.internal_url
	// (Worker-side key, not read here — see worker/src/config.py); Core API
	// only needs to know which local port to bind.
	GRPCPort string `yaml:"grpc_port"`
	// InternalURL is Worker-side only (worker/src/config.py's core_api_base_url) —
	// Core API never reads it, but it must round-trip through LoadFromFile/
	// SaveToFile (system_settings.go) like every other field here, or saving
	// unrelated settings would silently delete Worker's dial-back address.
	InternalURL string `yaml:"internal_url"`
}

type AuthConfig struct {
	TokenPrefix string `yaml:"token_prefix"`
}

type SQLiteConfig struct {
	Path string `yaml:"path" json:"path"`
}

type PostgresConfig struct {
	DSN string `yaml:"dsn" json:"dsn"`
}

// StorageConfig, WorkerConfig, EmbeddingConfig, LLMConfig, ProviderConfig,
// SplitterConfig, I18nConfig and ChatConfig all carry json tags in addition
// to yaml, since the system settings page (system_settings.go) marshals them
// straight to/from the PUT /system/settings request body — one struct shape
// for both the config file and the API.
type StorageConfig struct {
	// Database selects the backend: "sqlite" (default, single-file, NAS/single-instance
	// deployments) or "postgres" (better concurrent-write performance, for larger/multi-
	// instance deployments). See docs/系统设计文档.md §3.x and docs/Todos.md.
	Database    string         `yaml:"database" json:"database"`
	SQLite      SQLiteConfig   `yaml:"sqlite" json:"sqlite"`
	Postgres    PostgresConfig `yaml:"postgres" json:"postgres"`
	VectorStore string         `yaml:"vector_store" json:"vector_store"`
	// VectorStorePath is Worker-side only (worker/src/config.py's
	// vector_store_path) — same round-trip-fidelity reasoning as
	// ServerConfig.InternalURL above.
	VectorStorePath string `yaml:"vector_store_path" json:"vector_store_path"`
	UploadDir       string `yaml:"upload_dir" json:"upload_dir"`
}

type WorkerConfig struct {
	// URL is Worker's gRPC dial target — a bare "host:port" authority (e.g.
	// "worker:8001" in Docker, "localhost:8001" locally), NOT an "http://" URL
	// (repurposed from the pre-gRPC-migration HTTP client base URL — see
	// .claude/memory/mynexus_grpc_migration.md).
	URL                string `yaml:"url" json:"url"`
	MaxConcurrentTasks int    `yaml:"max_concurrent_tasks" json:"max_concurrent_tasks"`
	TaskTimeoutSeconds int    `yaml:"task_timeout_seconds" json:"task_timeout_seconds"`
}

// ProviderConfig mirrors worker/src/config.py's ProviderConfig (same field
// set for both an OpenAI-compatible and an Ollama endpoint — APIKey stays
// unused/empty for Ollama). Core API never reads these values itself (only
// Worker does, when it embeds/generates), but the system settings page
// (system_settings.go) needs a typed shape to read/write this part of
// config.yaml, since it owns config.yaml as the single source of truth.
type ProviderConfig struct {
	APIKey  string `yaml:"api_key" json:"api_key"`
	BaseURL string `yaml:"base_url" json:"base_url"`
	Model   string `yaml:"model" json:"model"`
}

type LocalEmbeddingConfig struct {
	Model     string `yaml:"model" json:"model"`
	ModelPath string `yaml:"model_path" json:"model_path"`
}

type EmbeddingConfig struct {
	Provider string               `yaml:"provider" json:"provider"`
	OpenAI   ProviderConfig       `yaml:"openai" json:"openai"`
	Ollama   ProviderConfig       `yaml:"ollama" json:"ollama"`
	Local    LocalEmbeddingConfig `yaml:"local" json:"local"`
}

// LLMOpenAIConfig extends ProviderConfig with ChapterTokenBudget: the
// single-chapter input cap (in tokens, ~chars — see worker's
// text_split.fit_to_budget) the summary pipeline head/tail-samples down to
// before calling the LLM, so one huge chapter can't blow up token spend.
// 5000–50000; <= 0 disables the cap. Worker-side only (llm.provider must be
// "openai" for it to apply) — kept here for config.yaml round-trip fidelity.
//
// Timeout is the LLM request timeout in seconds (20–1800, default 90),
// worker-side only — see worker/src/nodes/llm/openai_llm.py.
type LLMOpenAIConfig struct {
	APIKey             string `yaml:"api_key" json:"api_key"`
	BaseURL            string `yaml:"base_url" json:"base_url"`
	Model              string `yaml:"model" json:"model"`
	ChapterTokenBudget int    `yaml:"chapter_token_budget" json:"chapter_token_budget"`
	Timeout            int    `yaml:"timeout" json:"timeout"`
}

// LLMOllamaConfig mirrors ProviderConfig but adds Timeout (LLM request
// timeout in seconds, 20–1800, default 90) — worker-side only, kept here for
// config.yaml round-trip fidelity.
type LLMOllamaConfig struct {
	APIKey  string `yaml:"api_key" json:"api_key"`
	BaseURL string `yaml:"base_url" json:"base_url"`
	Model   string `yaml:"model" json:"model"`
	Timeout int    `yaml:"timeout" json:"timeout"`
}

type LLMConfig struct {
	Provider string          `yaml:"provider" json:"provider"`
	OpenAI   LLMOpenAIConfig `yaml:"openai" json:"openai"`
	Ollama   LLMOllamaConfig `yaml:"ollama" json:"ollama"`
}

type SplitterConfig struct {
	ChunkSize    int    `yaml:"chunk_size" json:"chunk_size"`
	ChunkOverlap int    `yaml:"chunk_overlap" json:"chunk_overlap"`
	Strategy     string `yaml:"strategy" json:"strategy"`
}

type RetrievalConfig struct {
	Fusion        string  `yaml:"fusion" json:"fusion"`
	VectorWeight  float64 `yaml:"vector_weight" json:"vector_weight"`
	KeywordWeight float64 `yaml:"keyword_weight" json:"keyword_weight"`
}

type I18nConfig struct {
	DefaultLocale string   `yaml:"default_locale" json:"default_locale"`
	Supported     []string `yaml:"supported" json:"supported"`
}

// ChatConfig gates the end-user conversation ("会话") page/feature. When
// disabled, the /chat/* API rejects requests and the web-ui hides/blocks the
// conversation page — some deployments may not want an AI chat surface
// exposed at all (e.g. no LLM budget configured).
type ChatConfig struct {
	Enabled bool `yaml:"enabled" json:"enabled"`
	// MaxSessions caps how many chat sessions a single user may keep at once
	// (see ChatService.EnforceSessionLimit, called right after each new
	// session is created) — once over the cap, the oldest sessions (by
	// updated_at) are silently deleted, not blocked outright. <= 0 means no
	// limit.
	MaxSessions int `yaml:"max_sessions" json:"max_sessions"`
	// SlidingWindowSize 是发给 Worker 的最近 user/assistant 消息条数上限，
	// 更早的历史不进入 LLM；Worker 侧读取同键做防御性截断。<= 0 表示不限制。
	SlidingWindowSize int `yaml:"sliding_window_size" json:"sliding_window_size"`
	// MemoryEnabled 是 Worker 侧长期记忆摘要开关，Core API 不读取，
	// 仅为 config.yaml 全量写回而保留。
	MemoryEnabled bool `yaml:"memory_enabled" json:"memory_enabled"`
	// ReturnCitations 控制会话回答是否返回引用信息（SSE 引用帧、落库与历史接口），
	// 默认关闭；关闭后仍会内部计算引用用于会话命名。
	ReturnCitations bool `yaml:"return_citations" json:"return_citations"`
}

// DebugConfig is Worker-side only (Core API never reads it, same round-trip-
// fidelity reasoning as ServerConfig.InternalURL above) — it just needs to
// survive SaveToFile since the system settings page writes the whole Config.
// LLMLogging, when true, makes every LLM call (worker/src/nodes/llm/*.py)
// dump its request messages and full response text as a matched pair of
// files under the OS temp dir (see worker/src/util/debug_log.py and
// docs/部署说明.md "调试日志") — replay one with worker/tests/replay_llm_debug.py.
type DebugConfig struct {
	LLMLogging bool `yaml:"llm_logging" json:"llm_logging"`
}

// KeywordConfig caps how many whole-book content keywords (books.keywords —
// see worker/src/pipelines/summary.py) a book detail response returns.
// Applied at read time (dto.NewBookResponse), not at extraction/storage
// time, so raising the limit surfaces more of a book's already-extracted
// keywords immediately without re-summarizing it.
type KeywordConfig struct {
	MaxKeywords int `yaml:"max_keywords" json:"max_keywords"`
}

// SummaryConfig is Worker-side only (worker/src/config.py's
// skip_backmatter_chapters), same round-trip-fidelity reasoning as
// DebugConfig above. SkipBackmatterChapters, when true (the default), makes
// the EPUB/TXT parsers (worker/src/nodes/parsers/*.py) drop chapters whose
// cleaned title is an index/bibliography heading (see
// worker/src/util/chapter_title.py) instead of ingesting/summarizing them —
// system settings page, "生成章节总结时跳过书后参考书目及索引章节".
type SummaryConfig struct {
	SkipBackmatterChapters bool `yaml:"skip_backmatter_chapters" json:"skip_backmatter_chapters"`
}

type MyBooksConfig struct {
	BaseURL  string `yaml:"base_url" json:"base_url"`
	Username string `yaml:"username" json:"username"`
	Password string `yaml:"password" json:"password"`
}

type Config struct {
	Server    ServerConfig    `yaml:"server"`
	Auth      AuthConfig      `yaml:"auth"`
	Storage   StorageConfig   `yaml:"storage"`
	Worker    WorkerConfig    `yaml:"worker"`
	Embedding EmbeddingConfig `yaml:"embedding"`
	LLM       LLMConfig       `yaml:"llm"`
	Splitter  SplitterConfig  `yaml:"splitter"`
	I18n      I18nConfig      `yaml:"i18n"`
	Chat      ChatConfig      `yaml:"chat"`
	Keyword   KeywordConfig   `yaml:"keyword"`
	Retrieval RetrievalConfig `yaml:"retrieval"`
	Debug     DebugConfig     `yaml:"debug"`
	Summary   SummaryConfig   `yaml:"summary"`
	MyBooks   MyBooksConfig   `yaml:"mybooks" json:"mybooks"`

	// Port kept for backward-compatible direct access; mirrors Server.Port.
	// yaml:"-" so SaveToFile doesn't emit a spurious top-level "port" key.
	Port string `yaml:"-"`
}

func defaults() Config {
	return Config{
		Server: ServerConfig{Port: "8080", CORSOrigins: []string{"*"}, GRPCPort: "9090", InternalURL: "localhost:9090"},
		Auth:   AuthConfig{TokenPrefix: "mnx_"},
		Storage: StorageConfig{
			Database:        "sqlite",
			SQLite:          SQLiteConfig{Path: "./data/mynexus.db"},
			VectorStore:     "chroma",
			VectorStorePath: "./data/vectorstore",
			UploadDir:       "./data/uploads",
		},
		Worker: WorkerConfig{URL: "localhost:8001", MaxConcurrentTasks: 1, TaskTimeoutSeconds: 600},
		// Embedding/LLM/Splitter defaults mirror worker/src/config.py's
		// dataclass defaults — keep the two in sync if either changes.
		Embedding: EmbeddingConfig{
			Provider: "local",
			OpenAI:   ProviderConfig{BaseURL: "https://api.openai.com/v1", Model: "text-embedding-3-small"},
			Ollama:   ProviderConfig{BaseURL: "http://localhost:11434", Model: "nomic-embed-text"},
			Local:    LocalEmbeddingConfig{Model: "sentence-transformers/paraphrase-multilingual-MiniLM-L12-v2", ModelPath: "/data/models"},
		},
		LLM: LLMConfig{
			Provider: "openai",
			OpenAI:   LLMOpenAIConfig{BaseURL: "https://api.openai.com/v1", Model: "gpt-4o-mini", ChapterTokenBudget: 30000, Timeout: 90},
			Ollama:   LLMOllamaConfig{BaseURL: "http://localhost:11434", Model: "llama3", Timeout: 90},
		},
		Splitter:  SplitterConfig{ChunkSize: 150, ChunkOverlap: 30, Strategy: "token"},
		I18n:      I18nConfig{DefaultLocale: "zh-CN", Supported: []string{"zh-CN", "zh-TW", "en-US"}},
		Chat:      ChatConfig{Enabled: true, MaxSessions: 100, SlidingWindowSize: 8, MemoryEnabled: true},
		Keyword:   KeywordConfig{MaxKeywords: 50},
		Retrieval: RetrievalConfig{Fusion: "weighted", VectorWeight: 0.6, KeywordWeight: 0.4},
		Debug:     DebugConfig{LLMLogging: false},
		Summary:   SummaryConfig{SkipBackmatterChapters: true},
	}
}

// Load reads config.yaml (path from MYNEXUS_CONFIG_PATH, default ./config/config.yaml),
// falling back to built-in defaults when the file is absent, then applies environment
// variable overrides so Docker deployments can inject secrets without editing the file.
func Load() Config {
	cfg := defaults()

	path := os.Getenv("MYNEXUS_CONFIG_PATH")
	log.Printf("Loading config from %s", path)
	if path == "" {
		path = "./config/config.yaml"
	}
	if data, err := os.ReadFile(path); err == nil {
		if err := yaml.Unmarshal(data, &cfg); err != nil {
			log.Printf("WARN: failed to parse config %s: %v", path, err)
		}
	} else if !os.IsNotExist(err) {
		log.Printf("WARN: failed to read config %s: %v", path, err)
	}

	if v := os.Getenv("MYNEXUS_SERVER_PORT"); v != "" {
		cfg.Server.Port = v
	} else if v := os.Getenv("PORT"); v != "" {
		cfg.Server.Port = v
	}
	if v := os.Getenv("MYNEXUS_WORKER_URL"); v != "" {
		cfg.Worker.URL = v
	}
	if v := os.Getenv("MYNEXUS_STORAGE_SQLITE_PATH"); v != "" {
		cfg.Storage.SQLite.Path = v
	}
	if v := os.Getenv("MYNEXUS_STORAGE_DATABASE"); v != "" {
		cfg.Storage.Database = v
	}
	if v := os.Getenv("MYNEXUS_STORAGE_POSTGRES_DSN"); v != "" {
		cfg.Storage.Postgres.DSN = v
	}
	if v := os.Getenv("MYNEXUS_STORAGE_UPLOAD_DIR"); v != "" {
		cfg.Storage.UploadDir = v
	}
	if v := os.Getenv("MYNEXUS_SERVER_GRPC_PORT"); v != "" {
		cfg.Server.GRPCPort = v
	}
	if v := os.Getenv("MYNEXUS_CHAT_ENABLED"); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			cfg.Chat.Enabled = b
		}
	}
	if v := os.Getenv("MYNEXUS_CHAT_SLIDING_WINDOW_SIZE"); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			cfg.Chat.SlidingWindowSize = n
		}
	}
	if v := os.Getenv("MYNEXUS_DEBUG_LLM_LOGGING"); v != "" {
		if b, err := strconv.ParseBool(v); err == nil {
			cfg.Debug.LLMLogging = b
		}
	}

	cfg.Port = cfg.Server.Port
	return cfg
}

// FilePath returns the config.yaml path Load() would read (MYNEXUS_CONFIG_PATH
// or the default), for callers that need to read/write the file directly —
// see system_settings.go.
func FilePath() string {
	path := os.Getenv("MYNEXUS_CONFIG_PATH")
	if path == "" {
		path = "./config/config.yaml"
	}
	return path
}

// LoadFromFile reads config.yaml with no environment variable overrides
// applied, unlike Load(). Used by the system settings save flow so that
// env-injected values (e.g. a Docker Compose secret) never get baked into
// the on-disk file as a side effect of saving unrelated settings — the
// server/auth sections in particular are round-tripped from exactly what's
// on disk, not from the possibly-env-overridden in-memory Config.
func LoadFromFile() (Config, error) {
	cfg := defaults()
	data, err := os.ReadFile(FilePath())
	if err != nil {
		return cfg, err
	}
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return cfg, err
	}
	return cfg, nil
}

// SaveToFile re-serializes the whole Config struct as config.yaml. This is a
// full rewrite (not a partial/in-place edit), so hand-written comments in the
// existing file are lost — a deliberate simplicity/robustness trade-off for
// the system settings page (see docs/部署说明.md).
func SaveToFile(cfg Config) error {
	data, err := yaml.Marshal(cfg)
	if err != nil {
		return err
	}
	target := FilePath()
	dir := filepath.Dir(target)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".config-*.yaml.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, target); err != nil {
		return err
	}
	cleanup = false
	return nil
}
