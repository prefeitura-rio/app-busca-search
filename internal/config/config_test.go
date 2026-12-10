package config

import (
	"os"
	"strings"
	"testing"
)

// DEV-1146: o Google desligou text-embedding-004 (14/01/2026), gemini-3-pro-preview (09/03/2026)
// e gemini-2.0-flash (01/06/2026). Os modelos padrão não podem apontar para eles nem para um
// modelo preview, que o Google também descontinua.
var modelosGeminiDescontinuados = []string{
	"text-embedding-004",
	"embedding-001",
	"gemini-3-pro-preview",
	"gemini-2.0-flash",
	"gemini-2.5-flash",
}

// loadConfigSemGemini carrega a configuração com as duas coleções obrigatórias e sem nenhuma
// variável GEMINI_*, como num pod cujo Secret não as define.
func loadConfigSemGemini(t *testing.T) *Config {
	t.Helper()
	t.Setenv("SEARCHABLE_COLLECTIONS", "prefrio_services_base")
	t.Setenv("COLLECTION_CONFIGS", `{"prefrio_services_base":{"type":"service","title_field":"title","desc_field":"description"}}`)
	for _, key := range []string{"GEMINI_API_KEY", "GEMINI_EMBEDDING_MODEL", "GEMINI_CHAT_MODEL"} {
		t.Setenv(key, "") // registra a restauração do valor original ao fim do teste
		if err := os.Unsetenv(key); err != nil {
			t.Fatalf("os.Unsetenv(%s): %v", key, err)
		}
	}
	return LoadConfig()
}

func TestLoadConfig_ModelosGeminiPadraoSaoEstaveisEVigentes(t *testing.T) {
	cfg := loadConfigSemGemini(t)

	if cfg.GeminiEmbeddingModel != DefaultGeminiEmbeddingModel || cfg.GeminiChatModel != DefaultGeminiChatModel {
		t.Fatalf("padrões = (%q, %q), esperado (%q, %q)",
			cfg.GeminiEmbeddingModel, cfg.GeminiChatModel, DefaultGeminiEmbeddingModel, DefaultGeminiChatModel)
	}
	for name, model := range map[string]string{"embedding": cfg.GeminiEmbeddingModel, "chat": cfg.GeminiChatModel} {
		if model == "" {
			t.Errorf("modelo de %s padrão vazio", name)
		}
		if strings.Contains(model, "preview") {
			t.Errorf("modelo de %s padrão %q é um preview, que o Google descontinua", name, model)
		}
		for _, descontinuado := range modelosGeminiDescontinuados {
			if model == descontinuado {
				t.Errorf("modelo de %s padrão %q está descontinuado pelo Google", name, model)
			}
		}
	}
	// O schema de prefrio_services_base (embedding de 768 dimensões) foi criado para o
	// gemini-embedding-001: trocar o padrão pede reindexar os embeddings gravados.
	if cfg.GeminiEmbeddingModel != "gemini-embedding-001" {
		t.Errorf("embedding padrão = %q, esperado gemini-embedding-001 (o modelo do schema do Typesense)", cfg.GeminiEmbeddingModel)
	}
}

// A variável de ambiente continua mandando: quem opera troca o modelo sem novo deploy do código.
func TestLoadConfig_VariavelDeAmbienteSobrepoeModeloPadrao(t *testing.T) {
	loadConfigSemGemini(t)
	t.Setenv("GEMINI_EMBEDDING_MODEL", "gemini-embedding-2")
	t.Setenv("GEMINI_CHAT_MODEL", "gemini-3.8-flash")

	cfg := LoadConfig()
	if cfg.GeminiEmbeddingModel != "gemini-embedding-2" || cfg.GeminiChatModel != "gemini-3.8-flash" {
		t.Errorf("modelos = (%q, %q), esperado os da variável de ambiente", cfg.GeminiEmbeddingModel, cfg.GeminiChatModel)
	}
}
