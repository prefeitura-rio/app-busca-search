package handlers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
	v3 "github.com/prefeitura-rio/app-busca-search/internal/models/v3"
	"github.com/prefeitura-rio/app-busca-search/internal/search"
	"github.com/prefeitura-rio/app-busca-search/internal/search/adapter"
	"github.com/typesense/typesense-go/v3/typesense"
	"google.golang.org/genai"
)

// DEV-1146: o Gemini descontinuou text-embedding-004 e gemini-3-pro-preview. type=semantic
// devolvia 500 com o texto cru da resposta do Gemini no corpo.

// Modelos que o Gemini real recusa com 404 (a lista da página de deprecações do Google).
var modelosGeminiDescontinuados = map[string]bool{
	"text-embedding-004":   true,
	"gemini-3-pro-preview": true,
	"gemini-2.0-flash":     true,
}

// textoDoGemini são trechos da resposta do Gemini que nunca podem chegar ao cliente da API.
var textoDoGemini = []string{
	"text-embedding-004", "gemini-3-pro-preview", "v1beta", "models/", "not found", "is not found",
	"ListModels", "overloaded", "UNAVAILABLE", "NOT_FOUND", "embedContent", "Error 404", "Error 503",
}

var geminiPath = regexp.MustCompile(`^/v1beta/models/([^:/]+):(\w+)$`)

// fakeGemini responde como a API do Gemini: o embedding de 768 dimensões para um modelo
// vigente e 404 para um descontinuado; com down=true, 503 para tudo (Gemini fora do ar).
type fakeGemini struct {
	server *httptest.Server
	down   bool

	mu      sync.Mutex
	pedidos []string // "<modelo>:<método>" de cada chamada recebida
}

func newFakeGemini(t *testing.T, down bool) *fakeGemini {
	t.Helper()
	f := &fakeGemini{down: down}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m := geminiPath.FindStringSubmatch(r.URL.Path)
		if r.Method != http.MethodPost || m == nil {
			http.Error(w, "rota inesperada: "+r.Method+" "+r.URL.Path, http.StatusNotFound)
			return
		}
		model, method := m[1], m[2]
		f.mu.Lock()
		f.pedidos = append(f.pedidos, model+":"+method)
		f.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		if f.down {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = fmt.Fprint(w, `{"error":{"code":503,"message":"The model is overloaded. Please try again later.","status":"UNAVAILABLE"}}`)
			return
		}
		if modelosGeminiDescontinuados[model] {
			w.WriteHeader(http.StatusNotFound)
			_, _ = fmt.Fprintf(w, `{"error":{"code":404,"message":"models/%s is not found for API version v1beta, or is not supported for embedContent. Call ListModels to see the list of available models and their supported methods.","status":"NOT_FOUND"}}`, model)
			return
		}
		if method != "batchEmbedContents" {
			http.Error(w, "método inesperado: "+method, http.StatusNotImplemented)
			return
		}
		values := make([]string, 768)
		for i := range values {
			values[i] = "0.01"
		}
		_, _ = fmt.Fprintf(w, `{"embeddings":[{"values":[%s]}]}`, strings.Join(values, ","))
	}))
	t.Cleanup(f.server.Close)
	return f
}

func (f *fakeGemini) chamadas() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.pedidos...)
}

// semanticRouter monta GET /api/v3/search como em routes.go, com o Gemini falso (nil = sem
// Gemini) configurado por cfg.
func semanticRouter(t *testing.T, ts *cacheFakeTypesense, gem *fakeGemini, cfg adapter.GeminiConfig) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)

	var geminiAdapter *adapter.GeminiAdapter
	if gem != nil {
		client, err := genai.NewClient(context.Background(), &genai.ClientConfig{
			APIKey:      "test-key",
			Backend:     genai.BackendGeminiAPI,
			HTTPOptions: genai.HTTPOptions{BaseURL: gem.server.URL},
		})
		if err != nil {
			t.Fatalf("genai.NewClient: %v", err)
		}
		geminiAdapter = adapter.NewGeminiAdapter(client, cfg)
	}

	tsClient := typesense.NewClient(typesense.WithServer(ts.server.URL), typesense.WithAPIKey("test-key"))
	engine := search.NewEngine(
		adapter.NewTypesenseAdapter(tsClient, ts.server.URL, "test-key"),
		geminiAdapter,
		nil,
		nil,
		map[string]*v3.CollectionConfig{"prefrio_services_base": v3.DefaultPrefRioConfig()},
		"prefrio_services_base",
	)
	r := gin.New()
	r.GET("/api/v3/search", NewSearchHandlerV3(engine).Search)
	return r
}

func getSearch(r *gin.Engine, searchType string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v3/search?q=certid%C3%A3o&type="+searchType, nil))
	return w
}

// assertSemanticUnavailable confere o 503 tratado: corpo só com a mensagem fixa, sem nenhum
// trecho da resposta do Gemini.
func assertSemanticUnavailable(t *testing.T, w *httptest.ResponseRecorder) {
	t.Helper()
	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status %d, esperado 503; corpo %s", w.Code, w.Body.String())
	}
	var body map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("corpo não é JSON: %v (%s)", err, w.Body.String())
	}
	if len(body) != 1 || body["error"] != errSemanticUnavailable {
		t.Errorf("corpo %v, esperado só {error: %q}", body, errSemanticUnavailable)
	}
	for _, trecho := range textoDoGemini {
		if strings.Contains(w.Body.String(), trecho) {
			t.Errorf("o corpo expõe %q da resposta do Gemini: %s", trecho, w.Body.String())
		}
	}
}

// Com os modelos padrão (o que o pod usa quando o ambiente não define GEMINI_*), type=semantic
// consulta o modelo de embedding vigente e responde 200.
func TestSearchV3_SemanticComModelosPadraoDevolve200(t *testing.T) {
	ts := newCacheFakeTypesense(t)
	gem := newFakeGemini(t, false)
	r := semanticRouter(t, ts, gem, adapter.DefaultGeminiConfig())

	w := getSearch(r, "semantic")
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, esperado 200; corpo %s", w.Code, w.Body.String())
	}
	if got := gem.chamadas(); len(got) != 1 || got[0] != "gemini-embedding-001:batchEmbedContents" {
		t.Errorf("chamadas ao Gemini = %v, esperado só o embedding com gemini-embedding-001", got)
	}
	if ts.calls() == 0 {
		t.Error("o Typesense não recebeu a busca vetorial")
	}
}

// O texto da issue: o modelo de embedding descontinuado (404 do Gemini) não pode virar 500 com
// a mensagem crua; é um 503 tratado, e o Typesense nem é consultado.
func TestSearchV3_SemanticModeloDescontinuadoDevolve503SemTextoDoGemini(t *testing.T) {
	ts := newCacheFakeTypesense(t)
	gem := newFakeGemini(t, false)
	cfg := adapter.DefaultGeminiConfig()
	cfg.EmbeddingModel = "text-embedding-004" // GEMINI_EMBEDDING_MODEL ainda apontando para o desligado
	r := semanticRouter(t, ts, gem, cfg)

	w := getSearch(r, "semantic")
	assertSemanticUnavailable(t, w)

	if got := gem.chamadas(); len(got) != 1 || got[0] != "text-embedding-004:batchEmbedContents" {
		t.Errorf("chamadas ao Gemini = %v, esperado a tentativa com text-embedding-004", got)
	}
	if ts.calls() != 0 {
		t.Errorf("%d buscas no Typesense, esperado nenhuma sem o embedding", ts.calls())
	}
}

// Gemini fora do ar (503 do Google): mesma resposta tratada, sem o texto do Google.
func TestSearchV3_SemanticGeminiForaDoArDevolve503Tratado(t *testing.T) {
	ts := newCacheFakeTypesense(t)
	r := semanticRouter(t, ts, newFakeGemini(t, true), adapter.DefaultGeminiConfig())

	assertSemanticUnavailable(t, getSearch(r, "semantic"))
}

// Sem cliente Gemini (GEMINI_API_KEY ausente): também 503 tratado, não 500.
func TestSearchV3_SemanticSemGeminiDevolve503Tratado(t *testing.T) {
	ts := newCacheFakeTypesense(t)
	r := semanticRouter(t, ts, nil, adapter.GeminiConfig{})

	assertSemanticUnavailable(t, getSearch(r, "semantic"))
}

// hybrid e ai seguem respondendo 200 (caem para keyword) com o embedding descontinuado ou o
// Gemini fora, e o corpo não carrega a resposta do Gemini.
func TestSearchV3_HybridEAIComGeminiIndisponivelSeguem200(t *testing.T) {
	cases := []struct {
		name string
		down bool
		cfg  func() adapter.GeminiConfig
	}{
		{"embedding descontinuado", false, func() adapter.GeminiConfig {
			cfg := adapter.DefaultGeminiConfig()
			cfg.EmbeddingModel = "text-embedding-004"
			cfg.ChatModel = "gemini-3-pro-preview"
			return cfg
		}},
		{"Gemini fora do ar", true, adapter.DefaultGeminiConfig},
	}
	for _, tc := range cases {
		for _, searchType := range []string{"hybrid", "ai"} {
			t.Run(tc.name+"/"+searchType, func(t *testing.T) {
				ts := newCacheFakeTypesense(t)
				r := semanticRouter(t, ts, newFakeGemini(t, tc.down), tc.cfg())

				w := getSearch(r, searchType)
				if w.Code != http.StatusOK {
					t.Fatalf("status %d, esperado 200; corpo %s", w.Code, w.Body.String())
				}
				for _, trecho := range textoDoGemini {
					if strings.Contains(w.Body.String(), trecho) {
						t.Errorf("o corpo expõe %q da resposta do Gemini: %s", trecho, w.Body.String())
					}
				}
				if ts.calls() == 0 {
					t.Error("a busca por keyword não chegou ao Typesense")
				}
			})
		}
	}
}
