package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/prefeitura-rio/app-busca-search/internal/services"
	"github.com/typesense/typesense-go/v3/typesense"
)

// Mensagem que o Typesense falso devolve quando está indisponível: nunca pode chegar ao cliente.
const subcategoryFakeTypesenseLeak = "detalhe-interno-do-typesense"

// newSubcategoryFakeTypesense responde como o Typesense. Com legacyStatus != 0, a collection está
// num schema anterior ao v3, sem o campo sub_categoria: facet_by recusado com 404 e filter_by com
// legacyStatus, com as mensagens do Typesense. Com failAll, toda requisição responde 503.
func newSubcategoryFakeTypesense(t *testing.T, legacyStatus int, failAll bool) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if failAll {
			http.Error(w, `{"message":"`+subcategoryFakeTypesenseLeak+`"}`, http.StatusServiceUnavailable)
			return
		}
		if r.Method != http.MethodGet || r.URL.Path != "/collections/prefrio_services_base/documents/search" {
			http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
			return
		}
		query := r.URL.Query()
		if legacyStatus != 0 {
			if strings.Contains(query.Get("facet_by"), "sub_categoria") {
				http.Error(w, "{\"message\": \"Could not find a facet field named `sub_categoria` in the schema.\"}", http.StatusNotFound)
				return
			}
			if strings.Contains(query.Get("filter_by"), "sub_categoria") {
				http.Error(w, "{\"message\": \"Could not find a filter field named `sub_categoria` in the schema.\"}", legacyStatus)
				return
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"found": 0, "out_of": 3, "page": 1, "search_time_ms": 0, "hits": []interface{}{}, "facet_counts": []interface{}{},
			"request_params": map[string]interface{}{"collection_name": "prefrio_services_base", "per_page": 0, "q": "*"},
		})
	}))
	t.Cleanup(server.Close)
	return server
}

func subcategoryRouter(server *httptest.Server) *gin.Engine {
	gin.SetMode(gin.TestMode)
	client := typesense.NewClient(typesense.WithServer(server.URL), typesense.WithAPIKey("test-key"))
	handler := NewSubcategoryHandler(services.NewSubcategoryService(client, services.NewPopularityService()))
	r := gin.New()
	api := r.Group("/api/v1")
	api.GET("/categories/:category/subcategories", handler.GetSubcategories)
	api.GET("/subcategories/:subcategory/services", handler.GetServicesBySubcategory)
	return r
}

func assertNoSubcategoryTypesenseLeak(t *testing.T, body string) {
	t.Helper()
	for _, leak := range []string{subcategoryFakeTypesenseLeak, "details", "Could not find", "status:", "response:", "in the schema"} {
		if strings.Contains(body, leak) {
			t.Errorf("resposta vaza %q do Typesense: %s", leak, body)
		}
	}
}

// DEV-850: com a collection sem o campo sub_categoria (schema v3 não aplicado), as rotas de
// subcategoria respondem 200 com lista vazia, sem vazar a mensagem do Typesense.
func TestSubcategoryRoutes_MissingSchemaFieldRespondsEmpty(t *testing.T) {
	for _, legacyStatus := range []int{http.StatusBadRequest, http.StatusNotFound} {
		server := newSubcategoryFakeTypesense(t, legacyStatus, false)
		router := subcategoryRouter(server)

		t.Run("subcategorias/"+http.StatusText(legacyStatus), func(t *testing.T) {
			for _, path := range []string{
				"/api/v1/categories/" + url.PathEscape("Educação") + "/subcategories",
				"/api/v1/categories/" + url.PathEscape("Saúde") + "/subcategories?include_empty=true&sort_by=count&order=asc",
			} {
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
				if rec.Code != http.StatusOK {
					t.Fatalf("GET %s: status %d, quer 200; corpo %s", path, rec.Code, rec.Body.String())
				}
				assertNoSubcategoryTypesenseLeak(t, rec.Body.String())
				var resp struct {
					Subcategories      []interface{} `json:"subcategories"`
					TotalSubcategories *int          `json:"total_subcategories"`
					Category           string        `json:"category"`
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
					t.Fatalf("GET %s: corpo não é JSON: %v", path, err)
				}
				if resp.Subcategories == nil || len(resp.Subcategories) != 0 {
					t.Errorf("GET %s: subcategories = %v, quer lista vazia", path, resp.Subcategories)
				}
				if resp.TotalSubcategories == nil || *resp.TotalSubcategories != 0 {
					t.Errorf("GET %s: total_subcategories = %v, quer 0", path, resp.TotalSubcategories)
				}
				if resp.Category == "" {
					t.Errorf("GET %s: category vazio", path)
				}
			}
		})

		t.Run("serviços da subcategoria/"+http.StatusText(legacyStatus), func(t *testing.T) {
			for _, path := range []string{
				"/api/v1/subcategories/" + url.PathEscape("Vacinação") + "/services",
				"/api/v1/subcategories/" + url.PathEscape("Certidões") + "/services?category=Documentos&page=2&per_page=5",
			} {
				rec := httptest.NewRecorder()
				router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
				if rec.Code != http.StatusOK {
					t.Fatalf("GET %s: status %d, quer 200; corpo %s", path, rec.Code, rec.Body.String())
				}
				assertNoSubcategoryTypesenseLeak(t, rec.Body.String())
				var resp struct {
					Subcategory   string        `json:"subcategory"`
					Services      []interface{} `json:"services"`
					TotalServices *int          `json:"total_services"`
				}
				if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
					t.Fatalf("GET %s: corpo não é JSON: %v", path, err)
				}
				if resp.Services == nil || len(resp.Services) != 0 {
					t.Errorf("GET %s: services = %v, quer lista vazia", path, resp.Services)
				}
				if resp.TotalServices == nil || *resp.TotalServices != 0 {
					t.Errorf("GET %s: total_services = %v, quer 0", path, resp.TotalServices)
				}
				if resp.Subcategory == "" {
					t.Errorf("GET %s: subcategory vazio", path)
				}
			}
		})
	}
}

// DEV-850: qualquer outra falha do Typesense responde 500 genérico, sem o campo details nem a
// mensagem do driver (o detalhe fica só no log).
func TestSubcategoryRoutes_TypesenseFailureDoesNotLeak(t *testing.T) {
	router := subcategoryRouter(newSubcategoryFakeTypesense(t, 0, true))
	cases := map[string]string{
		"/api/v1/categories/" + url.PathEscape("Educação") + "/subcategories":                "Erro ao buscar subcategorias",
		"/api/v1/subcategories/" + url.PathEscape("Vacinação") + "/services":                 "Erro ao buscar serviços da subcategoria",
		"/api/v1/subcategories/Certidões/services?category=" + url.QueryEscape("Documentos"): "Erro ao buscar serviços da subcategoria",
	}
	for path, wantError := range cases {
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("GET %s: status %d, quer 500; corpo %s", path, rec.Code, rec.Body.String())
		}
		assertNoSubcategoryTypesenseLeak(t, rec.Body.String())
		var resp map[string]interface{}
		if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
			t.Fatalf("GET %s: corpo não é JSON: %v", path, err)
		}
		if resp["error"] != wantError {
			t.Errorf("GET %s: error = %v, quer %q", path, resp["error"], wantError)
		}
	}
}
