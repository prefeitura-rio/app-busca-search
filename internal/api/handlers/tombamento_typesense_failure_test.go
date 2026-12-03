package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/prefeitura-rio/app-busca-search/internal/config"
	internalts "github.com/prefeitura-rio/app-busca-search/internal/typesense"
)

// tombByOldServiceFake imita o Typesense para POST /admin/tombamentos e GET
// /admin/tombamentos/by-old-service. serviceStatus é a resposta da leitura do serviço novo em
// prefrio_services_base (200 existe, 404 não existe, 503 falha), searchStatus a da busca por serviço
// antigo em tombamentos_overlay (200 com searchHits tombamentos, 503 falha). creates conta as
// criações recebidas.
type tombByOldServiceFake struct {
	mu            sync.Mutex
	serviceStatus int
	searchStatus  int
	searchHits    int
	creates       int
}

func (f *tombByOldServiceFake) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")

	switch {
	// Collections existem (verificação de schema antes de cada operação).
	case r.Method == http.MethodGet && len(parts) == 2 && parts[0] == "collections":
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"name": parts[1], "num_documents": 0, "fields": []interface{}{}})

	case r.Method == http.MethodGet && len(parts) == 4 && parts[1] == "prefrio_services_base" && parts[2] == "documents":
		switch f.serviceStatus {
		case http.StatusOK:
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"id": parts[3], "nome_servico": "Servico Novo", "resumo": "resumo", "status": 1})
		case http.StatusNotFound:
			http.Error(w, `{"message":"Could not find a document with id: `+parts[3]+` `+tombamentoFakeTypesenseLeak+`"}`, http.StatusNotFound)
		default:
			http.Error(w, `{"message":"`+tombamentoFakeTypesenseLeak+`"}`, f.serviceStatus)
		}

	case r.Method == http.MethodGet && len(parts) == 4 && parts[1] == "tombamentos_overlay" && parts[3] == "search":
		if f.searchStatus != http.StatusOK {
			http.Error(w, `{"message":"`+tombamentoFakeTypesenseLeak+`"}`, f.searchStatus)
			return
		}
		hits := []interface{}{}
		for i := 0; i < f.searchHits; i++ {
			hits = append(hits, map[string]interface{}{"document": map[string]interface{}{
				"id": "tomb-existente", "origem": "1746_v2_llm", "id_servico_antigo": "antigo-1",
				"id_servico_novo": "svc-novo", "criado_em": 1700000000, "criado_por": "Autor Teste",
			}})
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"found": f.searchHits, "out_of": f.searchHits, "page": 1, "search_time_ms": 0, "hits": hits,
			"request_params": map[string]interface{}{"collection_name": "tombamentos_overlay", "per_page": 1, "q": "*"},
		})

	case r.Method == http.MethodPost && len(parts) == 3 && parts[1] == "tombamentos_overlay" && parts[2] == "documents":
		var doc map[string]interface{}
		if err := json.NewDecoder(r.Body).Decode(&doc); err != nil {
			http.Error(w, `{"message":"corpo inválido"}`, http.StatusBadRequest)
			return
		}
		f.creates++
		doc["id"] = "tomb-novo"
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(doc)

	default:
		http.Error(w, `{"message":"Not Found `+tombamentoFakeTypesenseLeak+`"}`, http.StatusNotFound)
	}
}

func (f *tombByOldServiceFake) createCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.creates
}

// tombByOldServiceRouter monta POST /admin/tombamentos e GET /admin/tombamentos/by-old-service como
// em routes.go, sem middleware, apontando para o Typesense falso.
func tombByOldServiceRouter(t *testing.T, fake *tombByOldServiceFake) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	server := httptest.NewServer(http.HandlerFunc(fake.serve))
	t.Cleanup(server.Close)
	u, err := url.Parse(server.URL)
	if err != nil {
		t.Fatalf("URL do Typesense falso: %v", err)
	}
	cfg := &config.Config{
		TypesenseProtocol: u.Scheme,
		TypesenseHost:     u.Hostname(),
		TypesensePort:     u.Port(),
		TypesenseAPIKey:   "test-key",
		GatewayBaseURL:    "https://gateway.test",
	}
	handler := NewTombamentoHandler(internalts.NewClient(cfg))

	r := gin.New()
	r.POST("/api/v1/admin/tombamentos", handler.CreateTombamento)
	r.GET("/api/v1/admin/tombamentos/by-old-service", handler.GetTombamentoByOldService)
	return r
}

const tombByOldServiceCreateBody = `{"origem":"1746_v2_llm","id_servico_antigo":"antigo-1","id_servico_novo":"svc-novo"}`

// POST /admin/tombamentos: 404 só quando o serviço novo não existe; falha do Typesense na leitura do
// serviço ou na checagem de duplicidade responde 500 genérico e não cria o tombamento (DEV-952).
func TestCreateTombamentoTypesenseFailures(t *testing.T) {
	tests := []struct {
		name        string
		fake        *tombByOldServiceFake
		wantCode    int
		wantError   string
		wantCreates int
	}{
		{
			name:      "serviço novo inexistente responde 404",
			fake:      &tombByOldServiceFake{serviceStatus: http.StatusNotFound, searchStatus: http.StatusOK},
			wantCode:  http.StatusNotFound,
			wantError: "Serviço novo não encontrado na collection prefrio_services_base",
		},
		{
			name:      "falha na leitura do serviço novo responde 500 sem vazar",
			fake:      &tombByOldServiceFake{serviceStatus: http.StatusServiceUnavailable, searchStatus: http.StatusOK},
			wantCode:  http.StatusInternalServerError,
			wantError: "Erro ao verificar serviço novo",
		},
		{
			name:      "falha na checagem de duplicidade responde 500 e não cria",
			fake:      &tombByOldServiceFake{serviceStatus: http.StatusOK, searchStatus: http.StatusServiceUnavailable},
			wantCode:  http.StatusInternalServerError,
			wantError: "Erro ao verificar tombamento existente",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := tt.fake
			router := tombByOldServiceRouter(t, fake)
			req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/tombamentos", strings.NewReader(tombByOldServiceCreateBody))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			assertTombamentoError(t, w, tt.wantCode, tt.wantError)
			if got := fake.createCount(); got != tt.wantCreates {
				t.Errorf("criações no Typesense = %d, esperado %d", got, tt.wantCreates)
			}
		})
	}
}

// POST /admin/tombamentos segue respondendo 409 para duplicata e 201 sem duplicata.
func TestCreateTombamentoDuplicateAndSuccess(t *testing.T) {
	dup := &tombByOldServiceFake{serviceStatus: http.StatusOK, searchStatus: http.StatusOK, searchHits: 1}
	router := tombByOldServiceRouter(t, dup)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/admin/tombamentos", strings.NewReader(tombByOldServiceCreateBody))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusConflict {
		t.Fatalf("POST com duplicata: status = %d, esperado 409; corpo: %s", w.Code, w.Body.String())
	}
	if dup.createCount() != 0 {
		t.Errorf("POST com duplicata criou tombamento")
	}

	ok := &tombByOldServiceFake{serviceStatus: http.StatusOK, searchStatus: http.StatusOK}
	router = tombByOldServiceRouter(t, ok)
	req = httptest.NewRequest(http.MethodPost, "/api/v1/admin/tombamentos", strings.NewReader(tombByOldServiceCreateBody))
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	router.ServeHTTP(w, req)
	if w.Code != http.StatusCreated {
		t.Fatalf("POST sem duplicata: status = %d, esperado 201; corpo: %s", w.Code, w.Body.String())
	}
	if ok.createCount() != 1 {
		t.Errorf("POST sem duplicata: criações = %d, esperado 1", ok.createCount())
	}
}

// GET /admin/tombamentos/by-old-service: 404 só quando a busca volta vazia; falha do Typesense
// responde 500 genérico sem vazar o erro (DEV-952).
func TestGetTombamentoByOldServiceTypesenseFailures(t *testing.T) {
	const path = "/api/v1/admin/tombamentos/by-old-service?origem=1746_v2_llm&id_servico_antigo=antigo-1"

	t.Run("busca vazia responde 404", func(t *testing.T) {
		router := tombByOldServiceRouter(t, &tombByOldServiceFake{searchStatus: http.StatusOK})
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		assertTombamentoError(t, w, http.StatusNotFound, "Tombamento não encontrado")
	})

	t.Run("falha do Typesense responde 500 sem vazar", func(t *testing.T) {
		router := tombByOldServiceRouter(t, &tombByOldServiceFake{searchStatus: http.StatusServiceUnavailable})
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		assertTombamentoError(t, w, http.StatusInternalServerError, "Erro ao buscar tombamento")
	})

	t.Run("tombamento existente responde 200", func(t *testing.T) {
		router := tombByOldServiceRouter(t, &tombByOldServiceFake{searchStatus: http.StatusOK, searchHits: 1})
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, esperado 200; corpo: %s", w.Code, w.Body.String())
		}
		var got map[string]interface{}
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatalf("corpo não é JSON: %v; corpo: %s", err, w.Body.String())
		}
		if got["id"] != "tomb-existente" || got["id_servico_novo"] != "svc-novo" {
			t.Errorf("tombamento = %s, esperado tomb-existente", w.Body.String())
		}
	})
}
