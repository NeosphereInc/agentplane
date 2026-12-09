package host

import (
	"strings"
	"testing"
)

func readConfig(source string) (Config, error) { return LoadConfig(strings.NewReader(source)) }

func TestConfiguration(t *testing.T) {
	t.Setenv("TEST_MODEL_TOKEN", "example")
	source := `{"name":"sample","model":"local","provider":"openai-compatible","base_url":"http://localhost:8001/v1","api_key_env":"TEST_MODEL_TOKEN","allowed_origins":["https://chat.example:8443"]}`
	{
		cfg, err := readConfig(source)
		if err != nil || len(cfg.AllowedOrigins) != 1 {
			t.Fatal(err)
		}
		m, err := cfg.model()
		if err != nil || m.Name != "local" || m.APIKey != "example" || m.BaseURL != "http://localhost:8001/v1" {
			t.Fatalf("bad resolved model or error: %v", err)
		}
	}
	for _, src := range []string{
		`{}`, `{"name":" ","model":"m"}`, `{"name":"x","model":"m","tools":[{"shell":"date"}]}`, `{"name":"x","model":"m"}{}`,
		`{"name":"x","model":"m","provider":"unsupported"}`, `{"name":"x","model":"m","provider":"openai-compatible"}`,
		`{"name":"x","model":"m","base_url":"file:///tmp/model"}`, `{"name":"x","model":"m","api_key_env":"MISSING_TEST_AGENT_ENGINE_KEY"}`,
		`{"name":"x","model":"m","allowed_origins":["http://localhost:3000/"]}`, `{"name":"x","model":"m","allowed_origins":["localhost:3000"]}`,
	} {
		cfg, err := readConfig(src)
		if err == nil {
			_, err = cfg.model()
		}
		if err == nil {
			t.Fatalf("accepted %s", src)
		}
	}
	if _, err := readConfig(`{"id":"old","name":"sample","model":"local"}`); err == nil || !strings.Contains(err.Error(), `unknown field "id"`) {
		t.Fatalf("readConfig with id returned %v, want an unknown field error", err)
	}
}

func TestModelEndpointFromCredentialReference(t *testing.T) {
	for _, tt := range []struct {
		name, keyEnv, provider, baseURL, want string
	}{
		{"OpenAI", "OPENAI_API_KEY", "", "", "https://api.openai.com/v1"},
		{"Together", "TOGETHER_API_KEY", "", "", "https://api.together.xyz/v1"},
		{"Anthropic", "ANTHROPIC_API_KEY", "", "", "https://api.anthropic.com/v1"},
		{"Gemini", "GEMINI_API_KEY", "", "", "https://generativelanguage.googleapis.com/v1beta/openai"},
		{"compatible format", "OPENAI_API_KEY", "openai-compatible", "", "https://api.openai.com/v1"},
		{"unknown reference", "PRIVATE_KEY", "", "", ""},
		{"conflicting provider", "GEMINI_API_KEY", "together", "", ""},
		{"alternate Together key", "PRIVATE_KEY", "together", "", "https://api.together.xyz/v1"},
		{"explicit proxy", "OPENAI_API_KEY", "", "http://localhost:8080/v1", "http://localhost:8080/v1"},
		{"keyless local model", "", "", "http://localhost:8080/v1", "http://localhost:8080/v1"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if tt.keyEnv != "" {
				t.Setenv(tt.keyEnv, "same-value-for-every-provider")
			}
			cfg := Config{Model: "example-model", APIKeyEnv: tt.keyEnv, Provider: tt.provider, BaseURL: tt.baseURL}
			model, err := cfg.model()
			if tt.want == "" {
				if err == nil {
					t.Fatalf("unexpected resolved endpoint %q", model.BaseURL)
				}
				return
			}
			if err != nil || model.BaseURL != tt.want {
				t.Fatalf("resolved base = %q, err = %v, want %q", model.BaseURL, err, tt.want)
			}
		})
	}
}
