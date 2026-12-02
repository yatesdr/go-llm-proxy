package config

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func validConfig() *Config {
	return &Config{
		Listen: ":8080",
		Models: []ModelConfig{
			{Name: "test-model", Backend: "http://localhost:8000/v1", Model: "test-model", Timeout: 300},
		},
		Keys: []KeyConfig{
			{Key: "sk-test-key", Name: "admin"},
		},
	}
}

func TestValidateConfig_Valid(t *testing.T) {
	cfg := validConfig()
	if err := validateConfig(cfg); err != nil {
		t.Fatalf("expected no error, got: %v", err)
	}
}

func TestValidateConfig_BackendSpecificReasoningEffort(t *testing.T) {
	cfg := validConfig()
	effort := "xhigh"
	cfg.Models[0].Defaults = &SamplingDefaults{ReasoningEffort: &effort}
	if err := validateConfig(cfg); err != nil {
		t.Fatalf("expected backend-specific reasoning effort to be accepted, got: %v", err)
	}
}

func TestValidateConfig_NoKeys(t *testing.T) {
	cfg := validConfig()
	cfg.Keys = nil
	// No keys is a warning, not an error.
	if err := validateConfig(cfg); err != nil {
		t.Fatalf("expected no error for empty keys, got: %v", err)
	}
}

func TestValidateConfig_MissingModelName(t *testing.T) {
	cfg := validConfig()
	cfg.Models[0].Name = ""
	err := validateConfig(cfg)
	if err == nil || !strings.Contains(err.Error(), "missing name") {
		t.Fatalf("expected missing name error, got: %v", err)
	}
}

func TestValidateConfig_MissingBackend(t *testing.T) {
	cfg := validConfig()
	cfg.Models[0].Backend = ""
	err := validateConfig(cfg)
	if err == nil || !strings.Contains(err.Error(), "missing backend") {
		t.Fatalf("expected missing backend error, got: %v", err)
	}
}

func TestValidateConfig_InvalidScheme(t *testing.T) {
	cfg := validConfig()
	cfg.Models[0].Backend = "ftp://localhost:8000/v1"
	err := validateConfig(cfg)
	if err == nil || !strings.Contains(err.Error(), "http or https") {
		t.Fatalf("expected scheme error, got: %v", err)
	}
}

func TestValidateConfig_BackendWithCredentials(t *testing.T) {
	cfg := validConfig()
	cfg.Models[0].Backend = "http://user:pass@localhost:8000/v1"
	err := validateConfig(cfg)
	if err == nil || !strings.Contains(err.Error(), "credentials") {
		t.Fatalf("expected credentials error, got: %v", err)
	}
}

func TestValidateConfig_DuplicateModelName(t *testing.T) {
	cfg := validConfig()
	cfg.Models = append(cfg.Models, ModelConfig{
		Name: "test-model", Backend: "http://localhost:8001/v1", Model: "test-model", Timeout: 300,
	})
	err := validateConfig(cfg)
	if err == nil || !strings.Contains(err.Error(), "duplicate model") {
		t.Fatalf("expected duplicate model error, got: %v", err)
	}
}

func TestValidateConfigAliases(t *testing.T) {
	tests := []struct {
		name    string
		aliases map[string]string
		wantErr string
	}{
		{name: "valid", aliases: map[string]string{"reviewer": "test-model"}},
		{name: "missing target", aliases: map[string]string{"reviewer": "missing"}, wantErr: "unknown model"},
		{name: "shadows model", aliases: map[string]string{"test-model": "test-model"}, wantErr: "conflicts with model"},
		{name: "alias chain", aliases: map[string]string{"reviewer": "fast", "fast": "test-model"}, wantErr: "may not target alias"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := validConfig()
			cfg.Aliases = tt.aliases
			err := validateConfig(cfg)
			if tt.wantErr == "" && err != nil {
				t.Fatalf("validateConfig: %v", err)
			}
			if tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("error = %v, want containing %q", err, tt.wantErr)
			}
		})
	}
}

func TestResolveModelName(t *testing.T) {
	cfg := validConfig()
	cfg.Aliases = map[string]string{"reviewer": "test-model", "CaseSensitive": "test-model"}
	for _, tt := range []struct{ in, want string }{
		{"test-model", "test-model"},
		{"reviewer", "test-model"},
		{"casesensitive", "casesensitive"},
		{"unknown", "unknown"},
	} {
		if got := ResolveModelName(cfg, tt.in); got != tt.want {
			t.Errorf("ResolveModelName(%q) = %q, want %q", tt.in, got, tt.want)
		}
	}
}

func TestValidateConfig_DuplicateKey(t *testing.T) {
	cfg := validConfig()
	cfg.Keys = append(cfg.Keys, KeyConfig{Key: "sk-test-key", Name: "dup"})
	err := validateConfig(cfg)
	if err == nil || !strings.Contains(err.Error(), "duplicate key") {
		t.Fatalf("expected duplicate key error, got: %v", err)
	}
}

func TestValidateConfig_KeyReferencesUnknownModel(t *testing.T) {
	cfg := validConfig()
	cfg.Keys[0].Models = []string{"nonexistent"}
	err := validateConfig(cfg)
	if err == nil || !strings.Contains(err.Error(), "unknown model") {
		t.Fatalf("expected unknown model error, got: %v", err)
	}
}

func TestValidateConfig_MissingKeyValue(t *testing.T) {
	cfg := validConfig()
	cfg.Keys[0].Key = ""
	err := validateConfig(cfg)
	if err == nil || !strings.Contains(err.Error(), "missing key value") {
		t.Fatalf("expected missing key error, got: %v", err)
	}
}

func TestValidateConfig_MissingHost(t *testing.T) {
	cfg := validConfig()
	cfg.Models[0].Backend = "http:///v1"
	err := validateConfig(cfg)
	if err == nil || !strings.Contains(err.Error(), "missing host") {
		t.Fatalf("expected missing host error, got: %v", err)
	}
}

func TestValidateConfig_ValidAnthropicType(t *testing.T) {
	cfg := validConfig()
	cfg.Models[0].Type = BackendAnthropic
	if err := validateConfig(cfg); err != nil {
		t.Fatalf("expected no error for anthropic type, got: %v", err)
	}
}

func TestValidateConfig_ValidOpenAIType(t *testing.T) {
	cfg := validConfig()
	cfg.Models[0].Type = BackendOpenAI
	if err := validateConfig(cfg); err != nil {
		t.Fatalf("expected no error for openai type, got: %v", err)
	}
}

func TestValidateConfig_UnknownType(t *testing.T) {
	cfg := validConfig()
	cfg.Models[0].Type = "gemini"
	err := validateConfig(cfg)
	if err == nil || !strings.Contains(err.Error(), "unknown type") {
		t.Fatalf("expected unknown type error, got: %v", err)
	}
}

func TestValidateConfig_ValidBedrockTypeWithIAMKeys(t *testing.T) {
	cfg := validConfig()
	cfg.Models[0].Type = BackendBedrock
	cfg.Models[0].Backend = "https://bedrock-runtime.us-east-1.amazonaws.com"
	cfg.Models[0].Region = "us-east-1"
	cfg.Models[0].AWSAccessKey = "AKIAEXAMPLE"
	cfg.Models[0].AWSSecretKey = "secret"
	if err := validateConfig(cfg); err != nil {
		t.Fatalf("expected no error for bedrock type with IAM keys, got: %v", err)
	}
}

func TestValidateConfig_ValidBedrockTypeWithAPIKey(t *testing.T) {
	cfg := validConfig()
	cfg.Models[0].Type = BackendBedrock
	cfg.Models[0].Backend = "https://bedrock-runtime.us-east-1.amazonaws.com"
	cfg.Models[0].Region = "us-east-1"
	cfg.Models[0].APIKey = "bdrk-key"
	if err := validateConfig(cfg); err != nil {
		t.Fatalf("expected no error for bedrock type with API key, got: %v", err)
	}
}

func TestValidateConfig_BedrockMissingRegion(t *testing.T) {
	cfg := validConfig()
	cfg.Models[0].Type = BackendBedrock
	cfg.Models[0].Backend = "https://bedrock-runtime.us-east-1.amazonaws.com"
	cfg.Models[0].APIKey = "bdrk-key"
	err := validateConfig(cfg)
	if err == nil || !strings.Contains(err.Error(), "region") {
		t.Fatalf("expected region required error, got: %v", err)
	}
}

func TestValidateConfig_BedrockMissingCredentials(t *testing.T) {
	cfg := validConfig()
	cfg.Models[0].Type = BackendBedrock
	cfg.Models[0].Backend = "https://bedrock-runtime.us-east-1.amazonaws.com"
	cfg.Models[0].Region = "us-east-1"
	err := validateConfig(cfg)
	if err == nil || !strings.Contains(err.Error(), "api_key") {
		t.Fatalf("expected credentials required error, got: %v", err)
	}
}

func TestValidateConfig_BedrockMissingSecretKey(t *testing.T) {
	cfg := validConfig()
	cfg.Models[0].Type = BackendBedrock
	cfg.Models[0].Backend = "https://bedrock-runtime.us-east-1.amazonaws.com"
	cfg.Models[0].Region = "us-east-1"
	cfg.Models[0].AWSAccessKey = "AKIAEXAMPLE"
	err := validateConfig(cfg)
	if err == nil || !strings.Contains(err.Error(), "aws_secret_key") {
		t.Fatalf("expected secret key required error, got: %v", err)
	}
}

func TestValidateConfig_ValidMessagesMode(t *testing.T) {
	for _, mode := range []string{"", "auto", "native", "translate"} {
		cfg := validConfig()
		cfg.Models[0].MessagesMode = mode
		if err := validateConfig(cfg); err != nil {
			t.Fatalf("expected no error for messages_mode %q, got: %v", mode, err)
		}
	}
}

func TestValidateConfig_UnknownMessagesMode(t *testing.T) {
	cfg := validConfig()
	cfg.Models[0].MessagesMode = "bogus"
	err := validateConfig(cfg)
	if err == nil || !strings.Contains(err.Error(), "unknown messages_mode") {
		t.Fatalf("expected unknown messages_mode error, got: %v", err)
	}
}

func TestValidateConfig_DeveloperRole(t *testing.T) {
	for _, role := range []string{"", "user", "system", "developer"} {
		cfg := validConfig()
		cfg.Models[0].DeveloperRole = role
		if err := validateConfig(cfg); err != nil {
			t.Fatalf("expected no error for developer_role %q, got: %v", role, err)
		}
	}
	cfg := validConfig()
	cfg.Models[0].DeveloperRole = "assistant"
	err := validateConfig(cfg)
	if err == nil || !strings.Contains(err.Error(), "unknown developer_role") {
		t.Fatalf("expected unknown developer_role error, got: %v", err)
	}
}

func TestApplySamplingDefaults_MaxTokensRespectsMaxCompletionTokens(t *testing.T) {
	maxTokens := 1024
	model := &ModelConfig{Name: "test", Defaults: &SamplingDefaults{MaxNewTokens: &maxTokens}}
	req := map[string]any{"max_completion_tokens": 77}
	model.ApplySamplingDefaults(req)
	if _, ok := req["max_tokens"]; ok {
		t.Errorf("max_tokens default must not be added next to a client max_completion_tokens: %v", req)
	}
}

func TestValidateConfig_DashboardRequiresMetrics(t *testing.T) {
	cfg := validConfig()
	cfg.UsageDashboard = true
	cfg.UsageDashboardPassword = "secret"
	err := validateConfig(cfg)
	if err == nil || !strings.Contains(err.Error(), "log_metrics") {
		t.Fatalf("expected log_metrics requirement error, got: %v", err)
	}
}

func TestValidateConfig_DashboardRequiresPassword(t *testing.T) {
	cfg := validConfig()
	cfg.LogMetrics = true
	cfg.UsageDashboard = true
	err := validateConfig(cfg)
	if err == nil || !strings.Contains(err.Error(), "usage_dashboard_password") {
		t.Fatalf("expected password requirement error, got: %v", err)
	}
}

func TestValidateConfig_DashboardValid(t *testing.T) {
	cfg := validConfig()
	cfg.LogMetrics = true
	cfg.UsageDashboard = true
	cfg.UsageDashboardPassword = "a-strong-password"
	if err := validateConfig(cfg); err != nil {
		t.Fatalf("expected no error for valid dashboard config, got: %v", err)
	}
}

func TestValidateConfig_DashboardDisabledNoValidation(t *testing.T) {
	cfg := validConfig()
	cfg.UsageDashboard = false
	cfg.UsageDashboardPassword = ""
	if err := validateConfig(cfg); err != nil {
		t.Fatalf("expected no error when dashboard disabled, got: %v", err)
	}
}

func TestValidateConfig_GlobalVisionProcessorValid(t *testing.T) {
	cfg := validConfig()
	cfg.Processors.Vision = "test-model"
	if err := validateConfig(cfg); err != nil {
		t.Fatalf("expected no error, got: %v", err)
	}
}

func TestValidateConfig_GlobalVisionProcessorUnknownModel(t *testing.T) {
	cfg := validConfig()
	cfg.Processors.Vision = "nonexistent"
	err := validateConfig(cfg)
	if err == nil || !strings.Contains(err.Error(), "processors.vision references unknown model") {
		t.Fatalf("expected unknown model error, got: %v", err)
	}
}

func TestValidateConfig_PerModelVisionProcessorValid(t *testing.T) {
	cfg := validConfig()
	cfg.Models = append(cfg.Models, ModelConfig{
		Name: "vision-model", Backend: "http://localhost:8001/v1", Model: "vision-model", Timeout: 300,
	})
	cfg.Models[0].Processors = &ProcessorsConfig{Vision: "vision-model"}
	if err := validateConfig(cfg); err != nil {
		t.Fatalf("expected no error, got: %v", err)
	}
}

func TestValidateConfig_PerModelVisionProcessorNone(t *testing.T) {
	cfg := validConfig()
	cfg.Models[0].Processors = &ProcessorsConfig{Vision: "none"}
	if err := validateConfig(cfg); err != nil {
		t.Fatalf("expected no error for vision=none, got: %v", err)
	}
}

func TestValidateConfig_PerModelVisionProcessorUnknown(t *testing.T) {
	cfg := validConfig()
	cfg.Models[0].Processors = &ProcessorsConfig{Vision: "nonexistent"}
	err := validateConfig(cfg)
	if err == nil || !strings.Contains(err.Error(), "processors.vision references unknown model") {
		t.Fatalf("expected unknown model error, got: %v", err)
	}
}

func TestValidateConfig_SupportsVisionField(t *testing.T) {
	cfg := validConfig()
	cfg.Models[0].SupportsVision = true
	if err := validateConfig(cfg); err != nil {
		t.Fatalf("expected no error for supports_vision, got: %v", err)
	}
}

func TestValidateConfig_ForcePipelineField(t *testing.T) {
	cfg := validConfig()
	cfg.Models[0].ForcePipeline = true
	if err := validateConfig(cfg); err != nil {
		t.Fatalf("expected no error for force_pipeline, got: %v", err)
	}
}

func TestApplySamplingDefaults(t *testing.T) {
	temp := 0.9
	topP := 0.95
	topK := 50
	maxTokens := 1024
	model := &ModelConfig{
		Name:    "test",
		Backend: "http://localhost:8000/v1",
		Defaults: &SamplingDefaults{
			Temperature:  &temp,
			TopP:         &topP,
			TopK:         &topK,
			MaxNewTokens: &maxTokens,
			Stop:         []string{"END", "STOP"},
		},
	}

	// Test that defaults are applied to empty request.
	req := map[string]any{"model": "test"}
	model.ApplySamplingDefaults(req)

	if req["temperature"] != temp {
		t.Errorf("expected temperature %v, got %v", temp, req["temperature"])
	}
	if req["top_p"] != topP {
		t.Errorf("expected top_p %v, got %v", topP, req["top_p"])
	}
	if req["top_k"] != topK {
		t.Errorf("expected top_k %v, got %v", topK, req["top_k"])
	}
	if req["max_tokens"] != maxTokens {
		t.Errorf("expected max_tokens %v, got %v", maxTokens, req["max_tokens"])
	}
	stop, ok := req["stop"].([]string)
	if !ok || len(stop) != 2 {
		t.Errorf("expected stop [END STOP], got %v", req["stop"])
	}

	// Test that existing values are not overwritten.
	req2 := map[string]any{
		"model":       "test",
		"temperature": 0.5,
		"max_tokens":  500,
	}
	model.ApplySamplingDefaults(req2)

	if req2["temperature"] != 0.5 {
		t.Errorf("temperature should not be overwritten, got %v", req2["temperature"])
	}
	if req2["max_tokens"] != 500 {
		t.Errorf("max_tokens should not be overwritten, got %v", req2["max_tokens"])
	}
	// But other defaults should be applied.
	if req2["top_p"] != topP {
		t.Errorf("expected top_p %v, got %v", topP, req2["top_p"])
	}
}

func TestApplySamplingDefaults_NilDefaults(t *testing.T) {
	model := &ModelConfig{
		Name:     "test",
		Backend:  "http://localhost:8000/v1",
		Defaults: nil,
	}

	req := map[string]any{"model": "test"}
	model.ApplySamplingDefaults(req)

	// Should not add any fields.
	if _, exists := req["temperature"]; exists {
		t.Error("should not add temperature when defaults is nil")
	}
}

func TestApplyPasswordEnvDefaults_YAMLWinsOverEnv(t *testing.T) {
	t.Setenv("GO_LLM_ADMIN_PASSWORD", "from-env")
	t.Setenv("GO_LLM_USAGE_DASHBOARD_PASSWORD", "from-env")

	cfg := &Config{AdminPassword: "from-yaml", UsageDashboardPassword: "from-yaml"}
	applyPasswordEnvDefaults(cfg)

	if cfg.AdminPassword != "from-yaml" {
		t.Errorf("expected YAML value to win, got %q", cfg.AdminPassword)
	}
	if cfg.UsageDashboardPassword != "from-yaml" {
		t.Errorf("expected YAML value to win, got %q", cfg.UsageDashboardPassword)
	}
}

func TestApplyPasswordEnvDefaults_EnvFillsEmpty(t *testing.T) {
	t.Setenv("GO_LLM_ADMIN_PASSWORD", "from-env")
	t.Setenv("GO_LLM_USAGE_DASHBOARD_PASSWORD", "from-env")

	cfg := &Config{}
	applyPasswordEnvDefaults(cfg)

	if cfg.AdminPassword != "from-env" {
		t.Errorf("expected env fallback, got %q", cfg.AdminPassword)
	}
	if cfg.UsageDashboardPassword != "from-env" {
		t.Errorf("expected env fallback, got %q", cfg.UsageDashboardPassword)
	}
}

func TestApplyPasswordEnvDefaults_BothUnsetStaysEmpty(t *testing.T) {
	cfg := &Config{}
	applyPasswordEnvDefaults(cfg)

	if cfg.AdminPassword != "" {
		t.Errorf("expected empty admin password, got %q", cfg.AdminPassword)
	}
	if cfg.UsageDashboardPassword != "" {
		t.Errorf("expected empty usage dashboard password, got %q", cfg.UsageDashboardPassword)
	}
}

func TestUpstreamAuthConfigAndHeaders(t *testing.T) {
	tests := []struct {
		name       string
		model      ModelConfig
		wantHeader string
		wantValue  string
		absent     string
	}{
		{
			name:       "openai default",
			model:      ModelConfig{APIKey: "sk-1", Type: BackendOpenAI},
			wantHeader: "Authorization",
			wantValue:  "Bearer sk-1",
		},
		{
			name:       "anthropic default",
			model:      ModelConfig{APIKey: "ant-1", Type: BackendAnthropic},
			wantHeader: "X-Api-Key",
			wantValue:  "ant-1",
		},
		{
			name:       "custom raw header",
			model:      ModelConfig{APIKey: "lt-key", AuthHeaderName: "x-litellm-api-key", AuthScheme: AuthSchemeRaw},
			wantHeader: "X-Litellm-Api-Key",
			wantValue:  "lt-key",
			absent:     "Authorization",
		},
		{
			name:       "custom header defaults to raw",
			model:      ModelConfig{APIKey: "lt-key", AuthHeaderName: "x-litellm-api-key"},
			wantHeader: "X-Litellm-Api-Key",
			wantValue:  "lt-key",
			absent:     "Authorization",
		},
		{
			name:       "lowercase authorization defaults to bearer",
			model:      ModelConfig{APIKey: "tok", AuthHeaderName: "authorization"},
			wantHeader: "Authorization",
			wantValue:  "Bearer tok",
		},
		{
			name:       "custom header with explicit bearer",
			model:      ModelConfig{APIKey: "tok", AuthHeaderName: "X-Proxy-Auth", AuthScheme: AuthSchemeBearer},
			wantHeader: "X-Proxy-Auth",
			wantValue:  "Bearer tok",
		},
		{
			name:   "empty api key sends nothing",
			model:  ModelConfig{AuthHeaderName: "x-litellm-api-key", AuthScheme: AuthSchemeRaw},
			absent: "X-Litellm-Api-Key",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "http://example.com/v1/chat/completions", nil)
			ApplyUpstreamAuthHeaders(req, tc.model)
			if tc.wantHeader != "" {
				if got := req.Header.Get(tc.wantHeader); got != tc.wantValue {
					t.Errorf("header %s = %q, want %q", tc.wantHeader, got, tc.wantValue)
				}
			}
			if tc.absent != "" {
				if got := req.Header.Get(tc.absent); got != "" {
					t.Errorf("expected header %s to be absent, got %q", tc.absent, got)
				}
			}
		})
	}
}

func TestValidateConfig_AuthHeaderAndScheme(t *testing.T) {
	base := func(header, scheme string) *Config {
		return &Config{
			Models: []ModelConfig{{
				Name:           "m",
				Backends:       []BackendConfig{{URL: "http://localhost:8000/v1", APIKey: "k"}},
				AuthHeaderName: header,
				AuthScheme:     scheme,
			}},
		}
	}
	if err := validateConfig(base("x-litellm-api-key", "raw")); err != nil {
		t.Fatalf("valid custom auth rejected: %v", err)
	}
	if err := validateConfig(base("bad header", "raw")); err == nil {
		t.Error("expected error for invalid auth_header_name with whitespace")
	}
	if err := validateConfig(base("X-Test", "basic")); err == nil {
		t.Error("expected error for unknown auth_scheme")
	}
}

func TestApplySamplingDefaults_ExtraBody(t *testing.T) {
	model := &ModelConfig{
		Name: "glm",
		ExtraBody: map[string]any{
			"chat_template_kwargs": map[string]any{
				"enable_thinking": true,
				"clear_thinking":  false,
			},
			"repetition_penalty": 1.05,
		},
	}

	req1 := map[string]any{"model": "glm"}
	model.ApplySamplingDefaults(req1)
	kw1, _ := req1["chat_template_kwargs"].(map[string]any)
	if kw1["enable_thinking"] != true || kw1["clear_thinking"] != false {
		t.Fatalf("expected extra_body chat_template_kwargs merged, got %#v", req1["chat_template_kwargs"])
	}
	if req1["repetition_penalty"] != 1.05 {
		t.Fatalf("expected repetition_penalty=1.05, got %v", req1["repetition_penalty"])
	}

	// Mutating req1's nested map must not mutate the shared config map.
	kw1["enable_thinking"] = false
	if orig := model.ExtraBody["chat_template_kwargs"].(map[string]any)["enable_thinking"]; orig != true {
		t.Fatalf("shared ExtraBody map was mutated: %v", orig)
	}

	// Client-provided keys win, while sibling nested defaults still merge.
	req2 := map[string]any{
		"model": "glm",
		"chat_template_kwargs": map[string]any{
			"enable_thinking": false,
		},
		"repetition_penalty": 1.2,
	}
	model.ApplySamplingDefaults(req2)
	kw2, _ := req2["chat_template_kwargs"].(map[string]any)
	if kw2["enable_thinking"] != false {
		t.Errorf("client enable_thinking overwritten: %v", kw2["enable_thinking"])
	}
	if kw2["clear_thinking"] != false {
		t.Errorf("sibling clear_thinking default not merged: %v", kw2["clear_thinking"])
	}
	if req2["repetition_penalty"] != 1.2 {
		t.Errorf("client repetition_penalty overwritten: %v", req2["repetition_penalty"])
	}
}

func TestResolveModelName_GlobAndSuffix(t *testing.T) {
	cfg := &Config{
		Models: []ModelConfig{{Name: "big"}, {Name: "small"}, {Name: "claude-exact"}},
		Aliases: map[string]string{
			"claude-*":         "big",
			"claude-haiku-*":   "small",
			"claude-sonnet-4?": "big",
			"exact-alias":      "small",
		},
	}
	cases := map[string]string{
		"big":                       "big",
		"claude-exact":              "claude-exact", // real model beats glob
		"exact-alias":               "small",
		"claude-haiku-4-5-20251001": "small", // most specific glob wins
		"claude-opus-5":             "big",
		"claude-opus-5[1m]":         "big",
		"claude-haiku-4-5[1m]":      "small",
		"big[1m]":                   "big",
		"exact-alias[1m]":           "small",
		"claude-sonnet-45":          "big",
		"gpt-4":                     "gpt-4",
	}
	for in, want := range cases {
		if got := ResolveModelName(cfg, in); got != want {
			t.Errorf("ResolveModelName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestGlobMatch(t *testing.T) {
	for _, tc := range []struct {
		p, n string
		want bool
	}{
		{"*", "", true}, {"a*b", "axxb", true}, {"a*b", "axxbc", false},
		{"a*b*c", "abc", true}, {"a?c", "abc", true}, {"a?c", "ac", false},
		{"*x", "ax", true}, {"x*", "ax", false},
	} {
		if got := GlobMatch(tc.p, tc.n); got != tc.want {
			t.Errorf("GlobMatch(%q,%q)=%v want %v", tc.p, tc.n, got, tc.want)
		}
	}
}
