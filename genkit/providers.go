package genkit

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"sync"
	"time"

	"github.com/GoCodeAlone/workflow-plugin-agent/provider"
	gk "github.com/firebase/genkit/go/genkit"
	anthropicPlugin "github.com/firebase/genkit/go/plugins/anthropic"
	"github.com/firebase/genkit/go/plugins/compat_oai"
	openaiPlugin "github.com/firebase/genkit/go/plugins/compat_oai/openai"
	"github.com/firebase/genkit/go/plugins/googlegenai"
	ollamaPlugin "github.com/firebase/genkit/go/plugins/ollama"
	"github.com/openai/openai-go"
	"github.com/openai/openai-go/option"
)

// Default models per provider when none specified.
const (
	defaultAnthropicModel = "claude-sonnet-4-6"
	defaultOpenAIModel    = "gpt-4.1"
	defaultGeminiModel    = "gemini-2.5-flash"
	defaultOllamaModel    = "qwen3:8b"
)

// vertexCredsMu guards the GOOGLE_APPLICATION_CREDENTIALS env var
// to prevent races when multiple VertexAI providers initialize concurrently.
var vertexCredsMu sync.Mutex

// initGenkitWithPlugin creates a Genkit instance with a single plugin registered.
func initGenkitWithPlugin(ctx context.Context, plugin gk.GenkitOption) *gk.Genkit {
	return gk.Init(ctx, plugin)
}

func newAnthropicProvider(ctx context.Context, providerName, displayName, apiKey, model, baseURL string, maxTokens int) (provider.Provider, error) {
	if apiKey == "" {
		return nil, fmt.Errorf("%s: APIKey is required", providerName)
	}
	if model == "" {
		model = defaultAnthropicModel
	}
	if err := provider.ValidateBaseURL(baseURL); err != nil {
		return nil, fmt.Errorf("%s: %w", providerName, err)
	}
	p := &anthropicPlugin.Anthropic{APIKey: apiKey, BaseURL: baseURL}
	g := initGenkitWithPlugin(ctx, gk.WithPlugins(p))
	return &genkitProvider{
		g:         g,
		modelName: "anthropic/" + model,
		name:      providerName,
		maxTokens: maxTokens,
		authInfo: provider.AuthModeInfo{
			Mode:        "api_key",
			DisplayName: displayName,
			ServerSafe:  true,
		},
	}, nil
}

// NewAnthropicProvider creates a provider backed by Genkit's Anthropic plugin.
func NewAnthropicProvider(ctx context.Context, apiKey, model, baseURL string, maxTokens int) (provider.Provider, error) {
	return newAnthropicProvider(ctx, "anthropic", "Anthropic", apiKey, model, baseURL, maxTokens)
}

// NewAnthropicCompatibleProvider creates a provider for Anthropic-compatible endpoints.
func NewAnthropicCompatibleProvider(ctx context.Context, providerName, apiKey, model, baseURL string, maxTokens int) (provider.Provider, error) {
	return newAnthropicProvider(ctx, providerName, providerName, apiKey, model, baseURL, maxTokens)
}

// NewOpenAIProvider creates a provider backed by Genkit's OpenAI plugin.
func NewOpenAIProvider(ctx context.Context, apiKey, model, baseURL string, maxTokens int) (provider.Provider, error) {
	if apiKey == "" {
		return nil, fmt.Errorf("openai: APIKey is required")
	}
	if model == "" {
		model = defaultOpenAIModel
	}
	if err := provider.ValidateBaseURL(baseURL); err != nil {
		return nil, fmt.Errorf("openai: %w", err)
	}
	var extraOpts []option.RequestOption
	if baseURL != "" {
		extraOpts = append(extraOpts, option.WithBaseURL(baseURL))
	}
	p := &openaiPlugin.OpenAI{APIKey: apiKey, Opts: extraOpts}
	g := initGenkitWithPlugin(ctx, gk.WithPlugins(p))
	return &genkitProvider{
		g:            g,
		modelName:    "openai/" + model,
		name:         "openai",
		maxTokens:    maxTokens,
		customConfig: openAIGenerationConfig(maxTokens),
		authInfo: provider.AuthModeInfo{
			Mode:        "api_key",
			DisplayName: "OpenAI",
			ServerSafe:  true,
		},
	}, nil
}

// NewGoogleAIProvider creates a provider backed by Genkit's Google AI plugin (Gemini API).
func NewGoogleAIProvider(ctx context.Context, apiKey, model string, maxTokens int) (provider.Provider, error) {
	if apiKey == "" {
		return nil, fmt.Errorf("googleai: APIKey is required")
	}
	if model == "" {
		model = defaultGeminiModel
	}
	p := &googlegenai.GoogleAI{APIKey: apiKey}
	g := initGenkitWithPlugin(ctx, gk.WithPlugins(p))
	return &genkitProvider{
		g:         g,
		modelName: "googleai/" + model,
		name:      "googleai",
		maxTokens: maxTokens,
		authInfo: provider.AuthModeInfo{
			Mode:        "api_key",
			DisplayName: "Google AI (Gemini)",
			ServerSafe:  true,
		},
	}, nil
}

// anonymousOllamaTransport preserves the adapter's explicit unauthenticated
// contract even when upstream reads an ambient OLLAMA_API_KEY. Strip only
// Authorization on a private request clone, including redirected requests.
type anonymousOllamaTransport struct {
	base http.RoundTripper
}

func (t anonymousOllamaTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	out := req.Clone(req.Context())
	out.Header.Del("Authorization")
	return t.base.RoundTrip(out)
}

// NewOllamaProvider creates a provider backed by Genkit's Ollama plugin.
// contextWindow, when > 0, sets the Ollama num_ctx (KV cache size) and is
// also reported via ContextWindow() so the executor can tune compaction.
func NewOllamaProvider(ctx context.Context, model, serverAddress string, maxTokens, contextWindow int) (provider.Provider, error) {
	if serverAddress == "" {
		serverAddress = "http://localhost:11434"
	}
	if model == "" {
		model = defaultOllamaModel
	}
	p := &ollamaPlugin.Ollama{
		ServerAddress: serverAddress,
		Timeout:       300, // 5 min — model loading can be slow.
		HTTPClient:    &http.Client{Transport: anonymousOllamaTransport{base: http.DefaultTransport}},
	}
	g := initGenkitWithPlugin(ctx, gk.WithPlugins(p))

	// Upstream Ollama discovery caches capabilities from installed models.
	// Bound metadata I/O separately from the model generation timeout, and
	// explicitly register the selected chat model so missing metadata uses
	// the upstream static fallback rather than unrestricted dynamic claims.
	discoveryCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	_ = p.ListActions(discoveryCtx)
	cancel()
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("ollama: discover model capabilities: %w", err)
	}
	p.DefineModel(g, ollamaPlugin.ModelDefinition{Name: model, Type: "chat"}, nil)

	// Build Ollama-native config. Disable thinking by default — it adds
	// latency and leaks reasoning as text in complex multi-tool prompts.
	// Users who want thinking can enable it per-session later.
	ollamaCfg := &ollamaPlugin.GenerateContentConfig{
		Think: ollamaPlugin.ThinkEnabled(false),
	}
	if maxTokens > 0 {
		ollamaCfg.NumPredict = &maxTokens
	}
	if contextWindow > 0 {
		ollamaCfg.NumCtx = &contextWindow
	}

	return &genkitProvider{
		g:             g,
		modelName:     "ollama/" + model,
		name:          "ollama",
		maxTokens:     maxTokens,
		contextWindow: contextWindow,
		customConfig:  ollamaCfg,
		authInfo: provider.AuthModeInfo{
			Mode:        "none",
			DisplayName: "Ollama (local)",
			ServerSafe:  true,
		},
	}, nil
}

// NewOpenAICompatibleProvider creates a provider for OpenAI-compatible endpoints.
// Used for OpenRouter, Copilot, Cohere, HuggingFace, llama.cpp, etc.
func NewOpenAICompatibleProvider(ctx context.Context, providerName, apiKey, model, baseURL string, maxTokens int) (provider.Provider, error) {
	if model == "" {
		model = defaultOpenAIModel
	}
	// Skip SSRF validation for local providers that use localhost endpoints.
	switch providerName {
	case "llama_cpp", "local", "test":
		// Local providers intentionally use http://localhost — skip SSRF checks.
	default:
		if err := provider.ValidateBaseURL(baseURL); err != nil {
			return nil, fmt.Errorf("%s: %w", providerName, err)
		}
	}
	effectiveKey := apiKey
	if effectiveKey == "" {
		// Use a placeholder to avoid errors when no key is needed (e.g., local endpoints)
		effectiveKey = "no-key"
	}
	p := &compat_oai.OpenAICompatible{
		Provider: providerName,
		APIKey:   effectiveKey,
		BaseURL:  baseURL,
	}
	g := initGenkitWithPlugin(ctx, gk.WithPlugins(p))
	return &genkitProvider{
		g:            g,
		modelName:    providerName + "/" + model,
		name:         providerName,
		maxTokens:    maxTokens,
		customConfig: openAICompatibleGenerationConfig(maxTokens),
		authInfo: provider.AuthModeInfo{
			Mode:        "api_key",
			DisplayName: providerName,
			ServerSafe:  true,
		},
	}, nil
}

// NewAzureOpenAIProvider creates a provider for Azure OpenAI Service.
func NewAzureOpenAIProvider(ctx context.Context, resource, deploymentName, apiVersion, apiKey, entraToken string, maxTokens int) (provider.Provider, error) {
	if resource == "" {
		return nil, fmt.Errorf("openai_azure: resource is required")
	}
	if apiKey == "" && entraToken == "" {
		return nil, fmt.Errorf("openai_azure: apiKey or entraToken is required")
	}
	if apiVersion == "" {
		apiVersion = "2024-10-21"
	}

	baseURL := fmt.Sprintf("https://%s.openai.azure.com/openai/deployments/%s", resource, deploymentName)

	opts := []option.RequestOption{
		option.WithBaseURL(baseURL),
		option.WithHeaderDel("authorization"),
		option.WithQuery("api-version", apiVersion),
	}
	if apiKey != "" {
		opts = append(opts, option.WithHeader("api-key", apiKey))
	} else {
		opts = append(opts, option.WithHeader("authorization", "Bearer "+entraToken))
	}

	// Use a placeholder API key to avoid requiring OPENAI_API_KEY env var
	p := &openaiPlugin.OpenAI{APIKey: "azure-placeholder", Opts: opts}
	g := initGenkitWithPlugin(ctx, gk.WithPlugins(p))
	return &genkitProvider{
		g:            g,
		modelName:    "openai/" + deploymentName,
		name:         "openai_azure",
		maxTokens:    maxTokens,
		customConfig: openAIGenerationConfig(maxTokens),
		authInfo: provider.AuthModeInfo{
			Mode:        "azure",
			DisplayName: "OpenAI (Azure OpenAI Service)",
			ServerSafe:  true,
		},
	}, nil
}

func openAIGenerationConfig(maxTokens int) any {
	if maxTokens <= 0 {
		return nil
	}
	return &openai.ChatCompletionNewParams{MaxCompletionTokens: openai.Int(int64(maxTokens))}
}

func openAICompatibleGenerationConfig(maxTokens int) any {
	if maxTokens <= 0 {
		return nil
	}
	return &openai.ChatCompletionNewParams{MaxTokens: openai.Int(int64(maxTokens))}
}

// NewAnthropicFoundryProvider creates a provider for Anthropic on Azure AI Foundry.
func NewAnthropicFoundryProvider(ctx context.Context, resource, model, apiKey, entraToken string, maxTokens int) (provider.Provider, error) {
	if resource == "" {
		return nil, fmt.Errorf("anthropic_foundry: resource is required")
	}
	effectiveKey := apiKey
	if effectiveKey == "" {
		effectiveKey = entraToken
	}
	if effectiveKey == "" {
		return nil, fmt.Errorf("anthropic_foundry: apiKey or entraToken is required")
	}

	// Azure AI Foundry Anthropic endpoints
	baseURL := fmt.Sprintf("https://%s.services.ai.azure.com/models", resource)
	p := &anthropicPlugin.Anthropic{APIKey: effectiveKey, BaseURL: baseURL}
	g := initGenkitWithPlugin(ctx, gk.WithPlugins(p))
	return &genkitProvider{
		g:         g,
		modelName: "anthropic/" + model,
		name:      "anthropic_foundry",
		maxTokens: maxTokens,
		authInfo: provider.AuthModeInfo{
			Mode:        "azure",
			DisplayName: "Anthropic (Azure AI Foundry)",
			ServerSafe:  true,
		},
	}, nil
}

// NewVertexAIProvider creates a provider backed by Genkit's Vertex AI plugin.
func NewVertexAIProvider(ctx context.Context, projectID, region, model, credentialsJSON string, maxTokens int) (provider.Provider, error) {
	if projectID == "" {
		return nil, fmt.Errorf("vertexai: projectID is required")
	}
	if region == "" {
		region = "us-central1"
	}

	// Genkit's VertexAI plugin uses credentials.DetectDefault() which reads
	// GOOGLE_APPLICATION_CREDENTIALS. When inline JSON is provided, write it
	// to a temp file, set the env var, init Genkit, then clean up.
	var tempCredFile string
	if credentialsJSON != "" {
		vertexCredsMu.Lock()
		defer vertexCredsMu.Unlock()

		prevCreds := os.Getenv("GOOGLE_APPLICATION_CREDENTIALS")

		f, err := os.CreateTemp("", "vertexai-creds-*.json")
		if err != nil {
			return nil, fmt.Errorf("vertexai: create temp credentials file: %w", err)
		}
		tempCredFile = f.Name()
		if _, err := f.WriteString(credentialsJSON); err != nil {
			_ = f.Close()
			_ = os.Remove(tempCredFile)
			return nil, fmt.Errorf("vertexai: write credentials: %w", err)
		}
		_ = f.Close()
		_ = os.Setenv("GOOGLE_APPLICATION_CREDENTIALS", tempCredFile)
		defer func() {
			// Restore previous env var and remove temp file.
			if prevCreds == "" {
				_ = os.Unsetenv("GOOGLE_APPLICATION_CREDENTIALS")
			} else {
				_ = os.Setenv("GOOGLE_APPLICATION_CREDENTIALS", prevCreds)
			}
			_ = os.Remove(tempCredFile)
		}()
	}

	p := &googlegenai.VertexAI{
		ProjectID: projectID,
		Location:  region,
	}
	g := initGenkitWithPlugin(ctx, gk.WithPlugins(p))
	return &genkitProvider{
		g:         g,
		modelName: "vertexai/" + model,
		name:      "vertexai",
		maxTokens: maxTokens,
		authInfo: provider.AuthModeInfo{
			Mode:        "gcp",
			DisplayName: "Vertex AI",
			ServerSafe:  true,
		},
	}, nil
}

// newPTYProvider creates a ptyProvider for the given CLIAdapter.
// workDir optionally sets the working directory for the CLI process.
func newPTYProvider(adapter CLIAdapter, workDir string) (provider.Provider, error) {
	binPath, err := exec.LookPath(adapter.Binary())
	if err != nil {
		return nil, fmt.Errorf("pty provider %s: binary %q not found in PATH: %w", adapter.Name(), adapter.Binary(), err)
	}
	return &ptyProvider{
		adapter: adapter,
		binPath: binPath,
		workDir: workDir,
		timeout: 5 * time.Minute,
		authInfo: provider.AuthModeInfo{
			Mode:        "none",
			DisplayName: adapter.Name(),
			Description: "CLI-driven provider via PTY",
			ServerSafe:  false,
		},
	}, nil
}

// NewClaudeCodeProvider creates a provider backed by the `claude` CLI.
func NewClaudeCodeProvider(workDir string) (provider.Provider, error) {
	return newPTYProvider(ClaudeCodeAdapter{}, workDir)
}

// NewCopilotCLIProvider creates a provider backed by the `copilot` CLI.
func NewCopilotCLIProvider(workDir string) (provider.Provider, error) {
	return newPTYProvider(CopilotCLIAdapter{}, workDir)
}

// NewCodexCLIProvider creates a provider backed by the `codex` CLI.
func NewCodexCLIProvider(workDir string) (provider.Provider, error) {
	return newPTYProvider(CodexCLIAdapter{}, workDir)
}

// NewGeminiCLIProvider creates a provider backed by the `gemini` CLI.
func NewGeminiCLIProvider(workDir string) (provider.Provider, error) {
	return newPTYProvider(GeminiCLIAdapter{}, workDir)
}

// NewCursorCLIProvider creates a provider backed by the `agent` CLI (Cursor).
func NewCursorCLIProvider(workDir string) (provider.Provider, error) {
	return newPTYProvider(CursorCLIAdapter{}, workDir)
}

// NewBedrockProvider creates a provider for AWS Bedrock using the provider-neutral Converse API.
func NewBedrockProvider(ctx context.Context, providerName, region, model, accessKeyID, secretAccessKey, sessionToken, baseURL string, maxTokens int) (provider.Provider, error) {
	if secretAccessKey == "" {
		return nil, fmt.Errorf("%s: secretAccessKey is required", providerName)
	}
	if region == "" {
		region = "us-east-1"
	}
	return provider.NewBedrockProvider(provider.BedrockConfig{
		Name:            providerName,
		Region:          region,
		Model:           model,
		MaxTokens:       maxTokens,
		AccessKeyID:     accessKeyID,
		SecretAccessKey: secretAccessKey,
		SessionToken:    sessionToken,
		BaseURL:         baseURL,
	})
}
