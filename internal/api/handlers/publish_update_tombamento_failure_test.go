package handlers

import (
	"encoding/json"
	"io"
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

// publishTombFake imita o Typesense para PATCH /admin/services/:id/publish e PUT
// /admin/tombamentos/:id. serviceStatus é a resposta da leitura do serviço em prefrio_services_base
// (200 existe, 404 não existe, 503 falha), searchStatus a da busca por serviço antigo em
// tombamentos_overlay (200 com searchHits tombamentos, 503 falha) e createStatus a da criação do
// tombamento (201 cria, 503 falha). O tombamento "tomb-1" existe em tombamentos_overlay. creates e
// updates contam as escritas de tombamento recebidas.
type publishTombFake struct {
	mu            sync.Mutex
	serviceStatus int
	searchStatus  int
	searchHits    int
	createStatus  int
	creates       int
	updates       int
}

const publishTombExistingID = "tomb-1"

func (f *publishTombFake) serve(w http.ResponseWriter, r *http.Request) {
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
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"id": parts[3], "nome_servico": "Servico Teste", "resumo": "resumo", "status": 0})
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
				"id_servico_novo": "svc-1", "criado_em": 1700000000, "criado_por": "Autor Teste",
			}})
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"found": f.searchHits, "out_of": f.searchHits, "page": 1, "search_time_ms": 0, "hits": hits,
			"request_params": map[string]interface{}{"collection_name": "tombamentos_overlay", "per_page": 1, "q": "*"},
		})

	case len(parts) == 4 && parts[1] == "tombamentos_overlay" && parts[2] == "documents":
		if parts[3] != publishTombExistingID {
			http.Error(w, `{"message":"Could not find a document with id: `+parts[3]+` `+tombamentoFakeTypesenseLeak+`"}`, http.StatusNotFound)
			return
		}
		switch r.Method {
		case http.MethodGet:
			_ = json.NewEncoder(w).Encode(map[string]interface{}{
				"id": parts[3], "origem": "1746_v2_llm", "id_servico_antigo": "antigo-1",
				"id_servico_novo": "svc-1", "criado_em": 1700000000, "criado_por": "Autor Teste",
			})
		case http.MethodPatch:
			f.updates++
			body, _ := io.ReadAll(r.Body)
			_, _ = w.Write(body)
		default:
			http.Error(w, `{"message":"método não suportado"}`, http.StatusMethodNotAllowed)
		}

	case r.Method == http.MethodPost && len(parts) == 3 && parts[1] == "tombamentos_overlay" && parts[2] == "documents":
		if f.createStatus != http.StatusCreated {
			http.Error(w, `{"message":"`+tombamentoFakeTypesenseLeak+`"}`, f.createStatus)
			return
		}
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

func (f *publishTombFake) counts() (creates, updates int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.creates, f.updates
}

// publishTombRouter monta PATCH /admin/services/:id/publish e PUT /admin/tombamentos/:id como em
// routes.go, sem middleware, apontando para o Typesense falso.
func publishTombRouter(t *testing.T, fake *publishTombFake) *gin.Engine {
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
	client := internalts.NewClient(cfg)

	r := gin.New()
	r.PATCH("/api/v1/admin/services/:id/publish", NewAdminHandler(client).PublishService)
	r.PUT("/api/v1/admin/tombamentos/:id", NewTombamentoHandler(client).UpdateTombamento)
	return r
}

const publishWithTombamentoPath = "/api/v1/admin/services/svc-1/publish?origem=1746_v2_llm&id_servico_antigo=antigo-1"

// PATCH /admin/services/:id/publish: 404 só quando o serviço não existe; falha do Typesense na leitura
// do serviço, na checagem de duplicidade do tombamento ou na criação dele responde 500 genérico sem
// vazar o erro, e a checagem que falha não cria o tombamento (DEV-953).
func TestPublishServiceTypesenseFailures(t *testing.T) {
	tests := []struct {
		name        string
		path        string
		fake        *publishTombFake
		wantCode    int
		wantError   string
		wantCreates int
	}{
		{
			name:      "serviço inexistente responde 404",
			path:      "/api/v1/admin/services/svc-1/publish",
			fake:      &publishTombFake{serviceStatus: http.StatusNotFound},
			wantCode:  http.StatusNotFound,
			wantError: "Serviço não encontrado",
		},
		{
			name:      "falha na leitura do serviço responde 500 sem vazar",
			path:      "/api/v1/admin/services/svc-1/publish",
			fake:      &publishTombFake{serviceStatus: http.StatusServiceUnavailable},
			wantCode:  http.StatusInternalServerError,
			wantError: "Erro ao buscar serviço",
		},
		{
			name:      "falha na leitura do serviço com tombamento responde 500 e não cria",
			path:      publishWithTombamentoPath,
			fake:      &publishTombFake{serviceStatus: http.StatusServiceUnavailable, searchStatus: http.StatusOK, createStatus: http.StatusCreated},
			wantCode:  http.StatusInternalServerError,
			wantError: "Erro ao buscar serviço",
		},
		{
			name:      "falha na checagem de duplicidade responde 500 e não cria",
			path:      publishWithTombamentoPath,
			fake:      &publishTombFake{serviceStatus: http.StatusOK, searchStatus: http.StatusServiceUnavailable, createStatus: http.StatusCreated},
			wantCode:  http.StatusInternalServerError,
			wantError: "Erro ao verificar tombamento existente",
		},
		{
			name:      "falha ao criar o tombamento responde 500 sem vazar",
			path:      publishWithTombamentoPath,
			fake:      &publishTombFake{serviceStatus: http.StatusOK, searchStatus: http.StatusOK, createStatus: http.StatusServiceUnavailable},
			wantCode:  http.StatusInternalServerError,
			wantError: "Erro ao criar tombamento",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			router := publishTombRouter(t, tt.fake)
			w := httptest.NewRecorder()
			router.ServeHTTP(w, httptest.NewRequest(http.MethodPatch, tt.path, nil))
			assertTombamentoError(t, w, tt.wantCode, tt.wantError)
			if creates, _ := tt.fake.counts(); creates != tt.wantCreates {
				t.Errorf("criações de tombamento = %d, esperado %d", creates, tt.wantCreates)
			}
		})
	}
}

// PATCH /admin/services/:id/publish segue respondendo 409 sem criar quando já existe tombamento para o
// serviço antigo, e cria o tombamento quando a checagem confirma que ele não existe.
func TestPublishServiceTombamentoDuplicateCheck(t *testing.T) {
	t.Run("tombamento existente responde 409 e não cria", func(t *testing.T) {
		fake := &publishTombFake{serviceStatus: http.StatusOK, searchStatus: http.StatusOK, searchHits: 1, createStatus: http.StatusCreated}
		router := publishTombRouter(t, fake)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodPatch, publishWithTombamentoPath, nil))
		if w.Code != http.StatusConflict {
			t.Fatalf("status = %d, esperado 409; corpo: %s", w.Code, w.Body.String())
		}
		if creates, _ := fake.counts(); creates != 0 {
			t.Errorf("criações de tombamento = %d, esperado 0", creates)
		}
	})

	t.Run("tombamento inexistente segue e cria", func(t *testing.T) {
		fake := &publishTombFake{serviceStatus: http.StatusOK, searchStatus: http.StatusOK, createStatus: http.StatusCreated}
		router := publishTombRouter(t, fake)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodPatch, publishWithTombamentoPath, nil))
		if creates, _ := fake.counts(); creates != 1 {
			t.Fatalf("criações de tombamento = %d, esperado 1; status %d, corpo: %s", creates, w.Code, w.Body.String())
		}
		if w.Code == http.StatusNotFound || w.Code == http.StatusConflict {
			t.Errorf("status = %d depois de criar o tombamento; corpo: %s", w.Code, w.Body.String())
		}
	})
}

const updateTombamentoBody = `{"origem":"1746_v2_llm","id_servico_antigo":"antigo-1","id_servico_novo":"svc-1","observacoes":"ajuste"}`

// PUT /admin/tombamentos/:id: 404 só quando o serviço novo não existe; falha do Typesense na leitura
// dele responde 500 genérico sem vazar o erro e não atualiza o tombamento (DEV-953).
func TestUpdateTombamentoServiceCheck(t *testing.T) {
	tests := []struct {
		name        string
		fake        *publishTombFake
		wantCode    int
		wantError   string
		wantUpdates int
	}{
		{
			name:      "serviço novo inexistente responde 404",
			fake:      &publishTombFake{serviceStatus: http.StatusNotFound},
			wantCode:  http.StatusNotFound,
			wantError: "Serviço novo não encontrado na collection prefrio_services_base",
		},
		{
			name:      "falha na leitura do serviço novo responde 500 sem vazar",
			fake:      &publishTombFake{serviceStatus: http.StatusServiceUnavailable},
			wantCode:  http.StatusInternalServerError,
			wantError: "Erro ao verificar serviço novo",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			router := publishTombRouter(t, tt.fake)
			req := httptest.NewRequest(http.MethodPut, "/api/v1/admin/tombamentos/"+publishTombExistingID, strings.NewReader(updateTombamentoBody))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			assertTombamentoError(t, w, tt.wantCode, tt.wantError)
			if _, updates := tt.fake.counts(); updates != tt.wantUpdates {
				t.Errorf("atualizações de tombamento = %d, esperado %d", updates, tt.wantUpdates)
			}
		})
	}

	t.Run("serviço novo existente atualiza e responde 200", func(t *testing.T) {
		fake := &publishTombFake{serviceStatus: http.StatusOK}
		router := publishTombRouter(t, fake)
		req := httptest.NewRequest(http.MethodPut, "/api/v1/admin/tombamentos/"+publishTombExistingID, strings.NewReader(updateTombamentoBody))
		req.Header.Set("Content-Type", "application/json")
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("status = %d, esperado 200; corpo: %s", w.Code, w.Body.String())
		}
		if _, updates := fake.counts(); updates != 1 {
			t.Errorf("atualizações de tombamento = %d, esperado 1", updates)
		}
		var got map[string]interface{}
		if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
			t.Fatalf("corpo não é JSON: %v; corpo: %s", err, w.Body.String())
		}
		if got["id"] != publishTombExistingID || got["observacoes"] != "ajuste" || got["criado_por"] != "Autor Teste" {
			t.Errorf("tombamento atualizado = %s", w.Body.String())
		}
	})
}
