package handlers

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/prefeitura-rio/app-busca-search/internal/config"
	internalts "github.com/prefeitura-rio/app-busca-search/internal/typesense"
)

// tombamentoFakeTypesenseLeak é declarada em tombamento_read_after_create_test.go (mesmo pacote).

// Tombamento e serviço que existem no Typesense falso.
const (
	tombamentoExistingID = "tomb-1"
	tombamentoServiceID  = "svc-novo"
)

// newTombamentoLookupFakeTypesense responde como o Typesense às rotas de tombamento: a collection
// tombamentos_overlay existe, tombamentoExistingID é o único tombamento e tombamentoServiceID o
// único serviço. Documento inexistente responde 404 como o Typesense real. Com failAll, toda
// requisição responde 503, como um Typesense fora.
func newTombamentoLookupFakeTypesense(t *testing.T, failAll bool) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if failAll {
			http.Error(w, `{"message":"`+tombamentoFakeTypesenseLeak+`"}`, http.StatusServiceUnavailable)
			return
		}
		parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
		switch {
		case len(parts) == 2 && parts[0] == "collections" && r.Method == http.MethodGet:
			_ = json.NewEncoder(w).Encode(map[string]interface{}{"name": parts[1], "fields": []interface{}{}})
			return
		case len(parts) == 4 && parts[0] == "collections" && parts[2] == "documents":
			collection, id := parts[1], parts[3]
			exists := (collection == "tombamentos_overlay" && id == tombamentoExistingID) ||
				(collection == "prefrio_services_base" && id == tombamentoServiceID)
			if !exists {
				http.Error(w, `{"message":"Could not find a document with id: `+id+` `+tombamentoFakeTypesenseLeak+`"}`, http.StatusNotFound)
				return
			}
			switch r.Method {
			case http.MethodGet, http.MethodDelete:
				if collection == "tombamentos_overlay" {
					_ = json.NewEncoder(w).Encode(map[string]interface{}{
						"id": id, "origem": "1746_v2_llm", "id_servico_antigo": "antigo-1",
						"id_servico_novo": tombamentoServiceID, "criado_em": 1700000000, "criado_por": "Autor Teste",
					})
					return
				}
				_ = json.NewEncoder(w).Encode(map[string]interface{}{"id": id, "nome_servico": "Servico Novo", "status": 1})
				return
			case http.MethodPatch:
				body, _ := io.ReadAll(r.Body)
				_, _ = w.Write(body)
				return
			}
		}
		http.Error(w, `{"message":"Not Found `+tombamentoFakeTypesenseLeak+`"}`, http.StatusNotFound)
	}))
	t.Cleanup(server.Close)
	return server
}

// tombamentoLookupRouter monta as rotas de tombamento por id como em routes.go, sem middleware,
// apontando para o Typesense falso.
func tombamentoLookupRouter(t *testing.T, failAll bool) *gin.Engine {
	t.Helper()
	gin.SetMode(gin.TestMode)
	server := newTombamentoLookupFakeTypesense(t, failAll)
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
	r.GET("/api/v1/admin/tombamentos/:id", handler.GetTombamento)
	r.PUT("/api/v1/admin/tombamentos/:id", handler.UpdateTombamento)
	r.DELETE("/api/v1/admin/tombamentos/:id", handler.DeleteTombamento)
	return r
}

// assertTombamentoLookupError confere o status e a mensagem genérica, e que o corpo não leva o erro interno.
func assertTombamentoLookupError(t *testing.T, w *httptest.ResponseRecorder, wantCode int, wantError string) {
	t.Helper()
	body, _ := io.ReadAll(w.Body)
	if w.Code != wantCode {
		t.Fatalf("status = %d, esperado %d; corpo: %s", w.Code, wantCode, body)
	}
	var resp map[string]string
	if err := json.Unmarshal(body, &resp); err != nil {
		t.Fatalf("corpo não é JSON: %v; corpo: %s", err, body)
	}
	if resp["error"] != wantError {
		t.Errorf("error = %q, esperado %q", resp["error"], wantError)
	}
	for _, leak := range []string{tombamentoFakeTypesenseLeak, "status:", "response:", "Could not find"} {
		if strings.Contains(string(body), leak) {
			t.Errorf("corpo vaza erro interno (%q): %s", leak, body)
		}
	}
}

const tombamentoUpdateBody = `{"origem":"1746_v2_llm","id_servico_antigo":"antigo-1","id_servico_novo":"` + tombamentoServiceID + `"}`

func TestTombamentoByIDNotFoundAndInternalErrors(t *testing.T) {
	const missing = "15"
	tests := []struct {
		name      string
		failAll   bool
		method    string
		path      string
		body      string
		wantCode  int
		wantError string
	}{
		{
			name:      "DELETE de tombamento inexistente responde 404",
			method:    http.MethodDelete,
			path:      "/api/v1/admin/tombamentos/" + missing,
			wantCode:  http.StatusNotFound,
			wantError: "Tombamento não encontrado",
		},
		{
			name:      "DELETE com Typesense fora responde 500 sem vazar",
			failAll:   true,
			method:    http.MethodDelete,
			path:      "/api/v1/admin/tombamentos/" + tombamentoExistingID,
			wantCode:  http.StatusInternalServerError,
			wantError: "Erro ao deletar tombamento",
		},
		{
			name:      "GET de tombamento inexistente responde 404",
			method:    http.MethodGet,
			path:      "/api/v1/admin/tombamentos/" + missing,
			wantCode:  http.StatusNotFound,
			wantError: "Tombamento não encontrado",
		},
		{
			name:      "GET com Typesense fora responde 500 sem vazar",
			failAll:   true,
			method:    http.MethodGet,
			path:      "/api/v1/admin/tombamentos/" + tombamentoExistingID,
			wantCode:  http.StatusInternalServerError,
			wantError: "Erro ao buscar tombamento",
		},
		{
			name:      "PUT de tombamento inexistente responde 404",
			method:    http.MethodPut,
			path:      "/api/v1/admin/tombamentos/" + missing,
			body:      tombamentoUpdateBody,
			wantCode:  http.StatusNotFound,
			wantError: "Tombamento não encontrado",
		},
		{
			name:      "PUT com Typesense fora responde 500 sem vazar",
			failAll:   true,
			method:    http.MethodPut,
			path:      "/api/v1/admin/tombamentos/" + tombamentoExistingID,
			body:      tombamentoUpdateBody,
			wantCode:  http.StatusInternalServerError,
			wantError: "Erro ao buscar tombamento",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := tombamentoLookupRouter(t, tt.failAll)
			req := httptest.NewRequest(tt.method, tt.path, bytes.NewBufferString(tt.body))
			if tt.body != "" {
				req.Header.Set("Content-Type", "application/json")
			}
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			assertTombamentoLookupError(t, w, tt.wantCode, tt.wantError)
		})
	}
}

func TestTombamentoByIDExistingStillWorks(t *testing.T) {
	r := tombamentoLookupRouter(t, false)
	path := "/api/v1/admin/tombamentos/" + tombamentoExistingID

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET status = %d, esperado 200; corpo: %s", w.Code, w.Body.String())
	}

	req := httptest.NewRequest(http.MethodPut, path, bytes.NewBufferString(tombamentoUpdateBody))
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("PUT status = %d, esperado 200; corpo: %s", w.Code, w.Body.String())
	}

	w = httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, path, nil))
	if w.Code != http.StatusNoContent {
		t.Fatalf("DELETE status = %d, esperado 204; corpo: %s", w.Code, w.Body.String())
	}
}
