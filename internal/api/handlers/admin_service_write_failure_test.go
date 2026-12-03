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
	middlewares "github.com/prefeitura-rio/app-busca-search/internal/middleware"
	internalts "github.com/prefeitura-rio/app-busca-search/internal/typesense"
)

// serviceWriteFake imita o Typesense para as rotas admin de serviço. serviceStatus é a resposta da
// leitura do serviço em prefrio_services_base (200 existe, 404 não existe, 503 falha) e writeStatus a
// das gravações nela (criação, atualização e deleção: 2xx grava, 503 falha). writes conta as
// gravações recebidas. O histórico de versões (service_versions) sempre falha: é só aviso no log.
type serviceWriteFake struct {
	mu            sync.Mutex
	serviceStatus int
	writeStatus   int
	writes        int
}

func (f *serviceWriteFake) serve(w http.ResponseWriter, r *http.Request) {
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

	case parts[0] == "collections" && len(parts) >= 3 && parts[1] == "prefrio_services_base" && parts[2] == "documents" &&
		(r.Method == http.MethodPost || r.Method == http.MethodPatch || r.Method == http.MethodDelete):
		f.writes++
		if f.writeStatus >= 300 {
			http.Error(w, `{"message":"`+tombamentoFakeTypesenseLeak+`"}`, f.writeStatus)
			return
		}
		doc := map[string]interface{}{"id": "svc-1", "nome_servico": "Servico Teste", "resumo": "resumo"}
		if r.Method != http.MethodDelete {
			_ = json.NewDecoder(r.Body).Decode(&doc)
		}
		w.WriteHeader(f.writeStatus)
		_ = json.NewEncoder(w).Encode(doc)

	default:
		http.Error(w, `{"message":"`+tombamentoFakeTypesenseLeak+`"}`, http.StatusServiceUnavailable)
	}
}

func (f *serviceWriteFake) writeCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.writes
}

// serviceWriteRouter monta as rotas admin de serviço como em routes.go, apontando para o Typesense
// falso, com um usuário sintético no contexto (o que o middleware de JWT faria).
func serviceWriteRouter(t *testing.T, fake *serviceWriteFake) *gin.Engine {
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
	handler := NewAdminHandler(internalts.NewClient(cfg))

	r := gin.New()
	r.Use(func(c *gin.Context) {
		c.Set(middlewares.UserNameKey, "Autor Teste")
		c.Set(middlewares.UserCPFKey, "00000000000")
		c.Next()
	})
	r.POST("/api/v1/admin/services", handler.CreateService)
	r.GET("/api/v1/admin/services/:id", handler.GetService)
	r.PUT("/api/v1/admin/services/:id", handler.UpdateService)
	r.DELETE("/api/v1/admin/services/:id", handler.DeleteService)
	r.PATCH("/api/v1/admin/services/:id/publish", handler.PublishService)
	r.PATCH("/api/v1/admin/services/:id/unpublish", handler.UnpublishService)
	return r
}

const serviceWriteBody = `{"nome_servico":"Servico Teste","orgao_gestor":["SMTESTE"],"resumo":"resumo","tema_geral":"documentos","publico_especifico":["todos"],"status":0}`

// Rotas admin de criar, buscar, atualizar, deletar, publicar e despublicar serviço: 404 só quando o
// serviço não existe; falha do Typesense na leitura ou na gravação responde 500 genérico sem vazar o
// erro, e a leitura que falha não grava nada (DEV-963).
func TestAdminServiceTypesenseFailures(t *testing.T) {
	tests := []struct {
		name       string
		method     string
		path       string
		body       string
		fake       *serviceWriteFake
		wantCode   int
		wantError  string
		wantWrites int
	}{
		{
			name: "POST com falha na criação responde 500 sem vazar", method: http.MethodPost, path: "/api/v1/admin/services", body: serviceWriteBody,
			fake:     &serviceWriteFake{serviceStatus: http.StatusOK, writeStatus: http.StatusServiceUnavailable},
			wantCode: http.StatusInternalServerError, wantError: "Erro ao criar serviço", wantWrites: 1,
		},
		{
			name: "GET de serviço inexistente responde 404", method: http.MethodGet, path: "/api/v1/admin/services/svc-1",
			fake:     &serviceWriteFake{serviceStatus: http.StatusNotFound, writeStatus: http.StatusOK},
			wantCode: http.StatusNotFound, wantError: "Serviço não encontrado",
		},
		{
			name: "GET com falha na leitura responde 500", method: http.MethodGet, path: "/api/v1/admin/services/svc-1",
			fake:     &serviceWriteFake{serviceStatus: http.StatusServiceUnavailable, writeStatus: http.StatusOK},
			wantCode: http.StatusInternalServerError, wantError: "Erro ao buscar serviço",
		},
		{
			name: "PUT de serviço inexistente responde 404", method: http.MethodPut, path: "/api/v1/admin/services/svc-1", body: serviceWriteBody,
			fake:     &serviceWriteFake{serviceStatus: http.StatusNotFound, writeStatus: http.StatusOK},
			wantCode: http.StatusNotFound, wantError: "Serviço não encontrado",
		},
		{
			name: "PUT com falha na leitura responde 500 e não grava", method: http.MethodPut, path: "/api/v1/admin/services/svc-1", body: serviceWriteBody,
			fake:     &serviceWriteFake{serviceStatus: http.StatusServiceUnavailable, writeStatus: http.StatusOK},
			wantCode: http.StatusInternalServerError, wantError: "Erro ao buscar serviço",
		},
		{
			name: "PUT com falha na gravação responde 500 sem vazar", method: http.MethodPut, path: "/api/v1/admin/services/svc-1", body: serviceWriteBody,
			fake:     &serviceWriteFake{serviceStatus: http.StatusOK, writeStatus: http.StatusServiceUnavailable},
			wantCode: http.StatusInternalServerError, wantError: "Erro ao atualizar serviço", wantWrites: 1,
		},
		{
			name: "DELETE de serviço inexistente responde 404", method: http.MethodDelete, path: "/api/v1/admin/services/svc-1",
			fake:     &serviceWriteFake{serviceStatus: http.StatusNotFound, writeStatus: http.StatusOK},
			wantCode: http.StatusNotFound, wantError: "Serviço não encontrado",
		},
		{
			name: "DELETE com falha na leitura responde 500 e não deleta", method: http.MethodDelete, path: "/api/v1/admin/services/svc-1",
			fake:     &serviceWriteFake{serviceStatus: http.StatusServiceUnavailable, writeStatus: http.StatusOK},
			wantCode: http.StatusInternalServerError, wantError: "Erro ao deletar serviço",
		},
		{
			name: "DELETE com falha na deleção responde 500 sem vazar", method: http.MethodDelete, path: "/api/v1/admin/services/svc-1",
			fake:     &serviceWriteFake{serviceStatus: http.StatusOK, writeStatus: http.StatusServiceUnavailable},
			wantCode: http.StatusInternalServerError, wantError: "Erro ao deletar serviço", wantWrites: 1,
		},
		{
			name: "publish com falha na gravação responde 500 sem vazar", method: http.MethodPatch, path: "/api/v1/admin/services/svc-1/publish",
			fake:     &serviceWriteFake{serviceStatus: http.StatusOK, writeStatus: http.StatusServiceUnavailable},
			wantCode: http.StatusInternalServerError, wantError: "Erro ao publicar serviço", wantWrites: 1,
		},
		{
			name: "unpublish de serviço inexistente responde 404", method: http.MethodPatch, path: "/api/v1/admin/services/svc-1/unpublish",
			fake:     &serviceWriteFake{serviceStatus: http.StatusNotFound, writeStatus: http.StatusOK},
			wantCode: http.StatusNotFound, wantError: "Serviço não encontrado",
		},
		{
			name: "unpublish com falha na leitura responde 500 e não grava", method: http.MethodPatch, path: "/api/v1/admin/services/svc-1/unpublish",
			fake:     &serviceWriteFake{serviceStatus: http.StatusServiceUnavailable, writeStatus: http.StatusOK},
			wantCode: http.StatusInternalServerError, wantError: "Erro ao buscar serviço",
		},
		{
			name: "unpublish com falha na gravação responde 500 sem vazar", method: http.MethodPatch, path: "/api/v1/admin/services/svc-1/unpublish",
			fake:     &serviceWriteFake{serviceStatus: http.StatusOK, writeStatus: http.StatusServiceUnavailable},
			wantCode: http.StatusInternalServerError, wantError: "Erro ao despublicar serviço", wantWrites: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			router := serviceWriteRouter(t, tt.fake)
			var req *http.Request
			if tt.body != "" {
				req = httptest.NewRequest(tt.method, tt.path, strings.NewReader(tt.body))
				req.Header.Set("Content-Type", "application/json")
			} else {
				req = httptest.NewRequest(tt.method, tt.path, nil)
			}
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			assertTombamentoError(t, w, tt.wantCode, tt.wantError)
			if got := tt.fake.writeCount(); got != tt.wantWrites {
				t.Errorf("gravações no Typesense = %d, esperado %d", got, tt.wantWrites)
			}
		})
	}
}

// As rotas seguem respondendo 2xx quando o Typesense grava.
func TestAdminServiceWritesSucceed(t *testing.T) {
	tests := []struct {
		name     string
		method   string
		path     string
		body     string
		write    int
		wantCode int
	}{
		{name: "POST cria", method: http.MethodPost, path: "/api/v1/admin/services", body: serviceWriteBody, write: http.StatusCreated, wantCode: http.StatusCreated},
		{name: "PUT atualiza", method: http.MethodPut, path: "/api/v1/admin/services/svc-1", body: serviceWriteBody, write: http.StatusOK, wantCode: http.StatusOK},
		{name: "DELETE deleta", method: http.MethodDelete, path: "/api/v1/admin/services/svc-1", write: http.StatusOK, wantCode: http.StatusNoContent},
		{name: "publish publica", method: http.MethodPatch, path: "/api/v1/admin/services/svc-1/publish", write: http.StatusOK, wantCode: http.StatusOK},
		{name: "unpublish despublica", method: http.MethodPatch, path: "/api/v1/admin/services/svc-1/unpublish", write: http.StatusOK, wantCode: http.StatusOK},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fake := &serviceWriteFake{serviceStatus: http.StatusOK, writeStatus: tt.write}
			router := serviceWriteRouter(t, fake)
			var req *http.Request
			if tt.body != "" {
				req = httptest.NewRequest(tt.method, tt.path, strings.NewReader(tt.body))
				req.Header.Set("Content-Type", "application/json")
			} else {
				req = httptest.NewRequest(tt.method, tt.path, nil)
			}
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			if w.Code != tt.wantCode {
				t.Fatalf("status = %d, esperado %d; corpo: %s", w.Code, tt.wantCode, w.Body.String())
			}
			if got := fake.writeCount(); got != 1 {
				t.Errorf("gravações no Typesense = %d, esperado 1", got)
			}
		})
	}
}
