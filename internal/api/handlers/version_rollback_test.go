package handlers

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/prefeitura-rio/app-busca-search/internal/config"
	middlewares "github.com/prefeitura-rio/app-busca-search/internal/middleware"
	internalts "github.com/prefeitura-rio/app-busca-search/internal/typesense"
)

// Dados sintéticos do serviço usado no rollback.
const (
	rollbackServiceID     = "svc-rollback"
	rollbackCreatedAt     = int64(1700000000)
	rollbackCurrentSlug   = "servico-renomeado-svc-roll"
	rollbackPreviousSlug  = "servico-original-svc-roll"
	rollbackUserName      = "Pessoa Teste"
	rollbackUserCPF       = "00000000000"
	rollbackButtonURL     = "https://gateway.test/botao"
	rollbackTargetVersion = int64(1)
)

// rollbackFakeTypesense guarda o estado do Typesense falso do rollback: o serviço (lido e
// atualizado por PATCH) e as versões (buscadas por filter_by e criadas por POST).
type rollbackFakeTypesense struct {
	mu       sync.Mutex
	service  map[string]interface{}
	versions []map[string]interface{}
}

func newRollbackFakeTypesense(t *testing.T) (*rollbackFakeTypesense, *httptest.Server) {
	t.Helper()
	publishedAt := float64(1700000500)
	fake := &rollbackFakeTypesense{
		// Estado atual (versão 4): nome trocado, slug novo com o antigo no histórico, despublicado.
		service: map[string]interface{}{
			"id": rollbackServiceID, "nome_servico": "Servico Renomeado", "resumo": "resumo novo",
			"orgao_gestor": []interface{}{"ORGAO"}, "tema_geral": "documentos", "autor": "Autor Original",
			"status": 0, "awaiting_approval": true, "created_at": rollbackCreatedAt, "last_update": 1700000900,
			"slug": rollbackCurrentSlug, "slug_history": []interface{}{rollbackPreviousSlug},
			"buttons":      []interface{}{map[string]interface{}{"title": "Acessar", "url_service": rollbackButtonURL}},
			"extra_fields": map[string]interface{}{"chave": "valor"},
		},
		versions: []map[string]interface{}{
			rollbackVersionDoc(1, "create", "Servico Original", "resumo original", 0, false, nil),
			rollbackVersionDoc(2, "update", "Servico Renomeado", "resumo novo", 0, false, nil),
			rollbackVersionDoc(3, "update", "Servico Renomeado", "resumo novo", 1, false, &publishedAt),
			rollbackVersionDoc(4, "update", "Servico Renomeado", "resumo novo", 0, true, &publishedAt),
		},
	}
	server := httptest.NewServer(http.HandlerFunc(fake.serve))
	t.Cleanup(server.Close)
	return fake, server
}

func rollbackVersionDoc(n int64, changeType, nome, resumo string, status int, awaiting bool, publishedAt *float64) map[string]interface{} {
	doc := map[string]interface{}{
		"id": fmt.Sprintf("%s-v%d", rollbackServiceID, n), "service_id": rollbackServiceID, "version_number": n,
		"created_at": 1700000000 + n, "created_by": rollbackUserName, "created_by_cpf": rollbackUserCPF,
		"change_type": changeType, "is_rollback": false, "nome_servico": nome, "resumo": resumo,
		"orgao_gestor": []interface{}{"ORGAO"}, "tema_geral": "documentos", "autor": "Autor Original",
		"status": status, "awaiting_approval": awaiting, "search_content": nome,
	}
	if publishedAt != nil {
		doc["published_at"] = *publishedAt
	}
	return doc
}

func (f *rollbackFakeTypesense) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	switch {
	case r.Method == http.MethodGet && len(parts) == 2 && parts[1] == "service_versions":
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"name": "service_versions", "num_documents": len(f.versions), "fields": []interface{}{}})
	case len(parts) == 4 && parts[1] == "prefrio_services_base" && parts[3] == rollbackServiceID && r.Method == http.MethodGet:
		_ = json.NewEncoder(w).Encode(f.service)
	case len(parts) == 4 && parts[1] == "prefrio_services_base" && parts[3] == rollbackServiceID && r.Method == http.MethodPatch:
		var patch map[string]interface{}
		if err := json.NewDecoder(r.Body).Decode(&patch); err != nil {
			http.Error(w, `{"message":"corpo inválido"}`, http.StatusBadRequest)
			return
		}
		// Atualização parcial, como no Typesense: só os campos enviados mudam.
		for k, v := range patch {
			f.service[k] = v
		}
		_ = json.NewEncoder(w).Encode(f.service)
	case len(parts) == 4 && parts[1] == "service_versions" && parts[3] == "search" && r.Method == http.MethodGet:
		f.searchVersions(w, r.URL.Query())
	case len(parts) == 3 && parts[1] == "service_versions" && parts[2] == "documents" && r.Method == http.MethodPost:
		var doc map[string]interface{}
		if err := json.NewDecoder(r.Body).Decode(&doc); err != nil {
			http.Error(w, `{"message":"corpo inválido"}`, http.StatusBadRequest)
			return
		}
		doc["id"] = fmt.Sprintf("%s-v%d", rollbackServiceID, len(f.versions)+1)
		f.versions = append(f.versions, doc)
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(doc)
	default:
		http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
	}
}

// searchVersions atende os filter_by `service_id:=X` e `service_id:=X && version_number:=N`,
// com sort_by version_number:desc.
func (f *rollbackFakeTypesense) searchVersions(w http.ResponseWriter, q url.Values) {
	clauses := map[string]string{}
	for _, clause := range strings.Split(q.Get("filter_by"), " && ") {
		field, value, _ := strings.Cut(clause, ":=")
		clauses[field] = value
	}
	hits := make([]map[string]interface{}, 0)
	for _, doc := range f.versions {
		if clauses["service_id"] != "" && fmt.Sprint(doc["service_id"]) != clauses["service_id"] {
			continue
		}
		if v, ok := clauses["version_number"]; ok && fmt.Sprint(doc["version_number"]) != v {
			continue
		}
		hits = append(hits, map[string]interface{}{"document": doc})
	}
	if q.Get("sort_by") == "version_number:desc" {
		sort.SliceStable(hits, func(i, j int) bool {
			return versionNumberOf(hits[i]) > versionNumberOf(hits[j])
		})
	}
	found := len(hits)
	if perPage, err := strconv.Atoi(q.Get("per_page")); err == nil && perPage > 0 && len(hits) > perPage {
		hits = hits[:perPage]
	}
	_ = json.NewEncoder(w).Encode(map[string]interface{}{
		"found": found, "out_of": len(f.versions), "page": 1, "search_time_ms": 0, "hits": hits,
		"request_params": map[string]interface{}{"collection_name": "service_versions", "per_page": len(hits), "q": "*"},
	})
}

func versionNumberOf(hit map[string]interface{}) float64 {
	n, _ := strconv.ParseFloat(fmt.Sprint(hit["document"].(map[string]interface{})["version_number"]), 64)
	return n
}

func rollbackRouter(t *testing.T) (*rollbackFakeTypesense, *gin.Engine) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	fake, server := newRollbackFakeTypesense(t)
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
	handler := NewVersionHandler(internalts.NewClient(cfg))

	r := gin.New()
	// Usuário do JWT, como o middleware de autenticação deixa no contexto.
	r.Use(func(c *gin.Context) {
		c.Set(middlewares.UserNameKey, rollbackUserName)
		c.Set(middlewares.UserCPFKey, rollbackUserCPF)
		c.Next()
	})
	r.POST("/api/v1/admin/services/:id/rollback", handler.RollbackService)
	return fake, r
}

func TestRollbackServicePreservesNonVersionedFieldsAndMarksVersion(t *testing.T) {
	fake, router := rollbackRouter(t)

	body := strings.NewReader(fmt.Sprintf(`{"to_version": %d}`, rollbackTargetVersion))
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/admin/services/"+rollbackServiceID+"/rollback", body))
	respBody, _ := io.ReadAll(w.Body)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, esperado 200; corpo: %s", w.Code, respBody)
	}

	var resp struct {
		RolledBackTo    int64 `json:"rolled_back_to"`
		PreviousVersion int64 `json:"previous_version"`
		Service         struct {
			NomeServico string   `json:"nome_servico"`
			Resumo      string   `json:"resumo"`
			Slug        string   `json:"slug"`
			SlugHistory []string `json:"slug_history"`
			CreatedAt   int64    `json:"created_at"`
			Status      int      `json:"status"`
		} `json:"service"`
	}
	if err := json.Unmarshal(respBody, &resp); err != nil {
		t.Fatalf("corpo não é JSON: %v; corpo: %s", err, respBody)
	}
	if resp.RolledBackTo != rollbackTargetVersion || resp.PreviousVersion != 4 {
		t.Errorf("rolled_back_to=%d previous_version=%d, esperado %d e 4", resp.RolledBackTo, resp.PreviousVersion, rollbackTargetVersion)
	}

	// O conteúdo volta ao da versão alvo.
	if resp.Service.NomeServico != "Servico Original" || resp.Service.Resumo != "resumo original" {
		t.Errorf("conteúdo não voltou à versão 1: nome=%q resumo=%q", resp.Service.NomeServico, resp.Service.Resumo)
	}

	fake.mu.Lock()
	defer fake.mu.Unlock()
	stored := fake.service

	// Campos fora do snapshot da versão ficam como estavam, na resposta e no Typesense.
	if resp.Service.Slug != rollbackCurrentSlug || stored["slug"] != rollbackCurrentSlug {
		t.Errorf("slug: resposta=%q gravado=%v, esperado %q", resp.Service.Slug, stored["slug"], rollbackCurrentSlug)
	}
	if len(resp.Service.SlugHistory) != 1 || resp.Service.SlugHistory[0] != rollbackPreviousSlug {
		t.Errorf("slug_history = %v, esperado [%s]", resp.Service.SlugHistory, rollbackPreviousSlug)
	}
	if storedCreatedAt, _ := stored["created_at"].(float64); resp.Service.CreatedAt != rollbackCreatedAt || int64(storedCreatedAt) != rollbackCreatedAt {
		t.Errorf("created_at: resposta=%d gravado=%v, esperado %d", resp.Service.CreatedAt, stored["created_at"], rollbackCreatedAt)
	}
	buttons, _ := stored["buttons"].([]interface{})
	if len(buttons) != 1 {
		t.Errorf("buttons gravados = %v, esperado o botão existente preservado", stored["buttons"])
	}
	if extra, _ := stored["extra_fields"].(map[string]interface{}); extra["chave"] != "valor" {
		t.Errorf("extra_fields gravados = %v, esperado preservado", stored["extra_fields"])
	}

	// A versão nova é a 5, marcada como rollback para a versão alvo.
	if len(fake.versions) != 5 {
		t.Fatalf("versões gravadas = %d, esperado 5", len(fake.versions))
	}
	v5 := fake.versions[4]
	if fmt.Sprint(v5["version_number"]) != "5" || fmt.Sprint(v5["previous_version"]) != "4" {
		t.Errorf("versão nova: version_number=%v previous_version=%v, esperado 5 e 4", v5["version_number"], v5["previous_version"])
	}
	if v5["is_rollback"] != true {
		t.Errorf("is_rollback = %v, esperado true", v5["is_rollback"])
	}
	if fmt.Sprint(v5["rollback_to_version"]) != strconv.FormatInt(rollbackTargetVersion, 10) {
		t.Errorf("rollback_to_version = %v, esperado %d", v5["rollback_to_version"], rollbackTargetVersion)
	}
	if v5["change_type"] != "rollback" {
		t.Errorf("change_type = %v, esperado rollback", v5["change_type"])
	}
	if v5["change_reason"] != "Rollback para versão 1" {
		t.Errorf("change_reason = %v, esperado o padrão do rollback", v5["change_reason"])
	}
	if v5["nome_servico"] != "Servico Original" {
		t.Errorf("snapshot da versão nova: nome_servico = %v, esperado o da versão alvo", v5["nome_servico"])
	}
}
