package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/prefeitura-rio/app-busca-search/internal/models"
	"github.com/prefeitura-rio/app-busca-search/internal/services"
	"github.com/typesense/typesense-go/v3/typesense"
)

// paginationRecorderTypesense responde como o Typesense com resultado vazio e guarda o
// (page, per_page) de cada busca recebida, para provar que a rota só consulta o Typesense com
// a paginação que o cliente pediu e nunca com um valor que ela mesma inventou.
type paginationRecorderTypesense struct {
	mu     sync.Mutex
	params [][2]string
}

func newPaginationRecorderTypesense(t *testing.T) (*paginationRecorderTypesense, *httptest.Server) {
	t.Helper()
	rec := &paginationRecorderTypesense{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodGet || !strings.HasSuffix(r.URL.Path, "/documents/search") {
			http.Error(w, `{"message":"Not Found"}`, http.StatusNotFound)
			return
		}
		query := r.URL.Query()
		rec.mu.Lock()
		rec.params = append(rec.params, [2]string{query.Get("page"), query.Get("per_page")})
		rec.mu.Unlock()
		_, _ = w.Write([]byte(`{"found":0,"out_of":0,"page":1,"search_time_ms":0,"hits":[],"facet_counts":[],"request_params":{"collection_name":"x","per_page":0,"q":"*"}}`))
	}))
	t.Cleanup(server.Close)
	return rec, server
}

func (r *paginationRecorderTypesense) recorded() [][2]string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([][2]string(nil), r.params...)
}

func subcategoryServicesRouter(server *httptest.Server) *gin.Engine {
	gin.SetMode(gin.TestMode)
	client := typesense.NewClient(typesense.WithServer(server.URL), typesense.WithAPIKey("test-key"))
	handler := NewSubcategoryHandler(services.NewSubcategoryService(client, services.NewPopularityService()))
	r := gin.New()
	r.GET("/api/v1/subcategories/:subcategory/services", handler.GetServicesBySubcategory)
	return r
}

// DEV-1057: page e per_page que não são inteiros válidos respondem 400 identificando o
// parâmetro, antes de qualquer busca, em vez de cair nos padrões como se o pedido fosse aceito.
func TestGetServicesBySubcategoryRejectsInvalidPagination(t *testing.T) {
	const path = "/api/v1/subcategories/IPTU/services?category=Fazenda&"
	tests := []struct {
		query string
		param string
	}{
		{query: "page=abc", param: "page"},
		{query: "per_page=abc", param: "per_page"},
		{query: "page=abc;", param: "page"},
		{query: "per_page=abc;", param: "per_page"},
		{query: "page=%ZZ", param: "page"},
		{query: "per_page=%ZZ", param: "per_page"},
		{query: "page=", param: "page"},
		{query: "per_page=", param: "per_page"},
		{query: "page=1.5", param: "page"},
		{query: "per_page=1.5", param: "per_page"},
		{query: "page=9223372036854775808", param: "page"},
		{query: "per_page=9223372036854775808", param: "per_page"},
		{query: "page=2&page=abc", param: "page"},
		{query: "per_page=2&per_page=abc", param: "per_page"},
		{query: "page=2&page=0", param: "page"},
		{query: "per_page=2&per_page=101", param: "per_page"},
		{query: "page=0", param: "page"},
		{query: "page=-1", param: "page"},
		{query: "per_page=0", param: "per_page"},
		{query: "per_page=-5", param: "per_page"},
		{query: "per_page=101", param: "per_page"},
		{query: "per_page=500", param: "per_page"},
		{query: "page=abc&per_page=abc", param: "page"},
	}
	for _, tt := range tests {
		t.Run(tt.query, func(t *testing.T) {
			recorder, server := newPaginationRecorderTypesense(t)
			router := subcategoryServicesRouter(server)
			w := httptest.NewRecorder()

			router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path+tt.query, nil))

			if w.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, esperado 400; corpo: %s", w.Code, w.Body.String())
			}
			var body struct {
				Error string `json:"error"`
			}
			if err := json.NewDecoder(w.Body).Decode(&body); err != nil {
				t.Fatalf("resposta não é JSON: %v", err)
			}
			if !strings.Contains(body.Error, " "+tt.param+" ") {
				t.Errorf("error = %q, esperado que identifique %q", body.Error, tt.param)
			}
			if calls := recorder.recorded(); len(calls) != 0 {
				t.Errorf("Typesense recebeu %d buscas, esperado nenhuma", len(calls))
			}
		})
	}
}

// DEV-1057: os padrões 1 e 10 valem só para parâmetro omitido; inteiro válido segue até o
// Typesense e volta na resposta.
func TestGetServicesBySubcategoryUsesRequestedPaginationOrDefaults(t *testing.T) {
	const path = "/api/v1/subcategories/IPTU/services"
	tests := []struct {
		name    string
		query   string
		page    int
		perPage int
	}{
		{name: "ambos omitidos", page: 1, perPage: 10},
		{name: "só per_page informado", query: "?per_page=2", page: 1, perPage: 2},
		{name: "só page informado", query: "?page=2", page: 2, perPage: 10},
		{name: "limites inferiores", query: "?page=1&per_page=1", page: 1, perPage: 1},
		{name: "limite superior de per_page", query: "?page=3&per_page=100", page: 3, perPage: 100},
		{name: "com category", query: "?category=Fazenda&page=4&per_page=7", page: 4, perPage: 7},
		{name: "parâmetros codificados", query: "?%70age=%32&per%5Fpage=%34", page: 2, perPage: 4},
		{name: "repetidos válidos usam o primeiro", query: "?page=2&page=3&per_page=4&per_page=5", page: 2, perPage: 4},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			recorder, server := newPaginationRecorderTypesense(t)
			router := subcategoryServicesRouter(server)
			w := httptest.NewRecorder()

			router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path+tt.query, nil))

			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, esperado 200; corpo: %s", w.Code, w.Body.String())
			}
			var body models.SubcategoryServicesResponse
			if err := json.NewDecoder(w.Body).Decode(&body); err != nil {
				t.Fatalf("resposta não é JSON: %v", err)
			}
			if body.Page != tt.page || body.PerPage != tt.perPage {
				t.Errorf("resposta (page, per_page) = (%d, %d), esperado (%d, %d)", body.Page, body.PerPage, tt.page, tt.perPage)
			}
			calls := recorder.recorded()
			if len(calls) != 1 {
				t.Fatalf("Typesense recebeu %d buscas, esperado 1", len(calls))
			}
			wantPage, wantPerPage := strconv.Itoa(tt.page), strconv.Itoa(tt.perPage)
			if calls[0][0] != wantPage || calls[0][1] != wantPerPage {
				t.Errorf("Typesense recebeu (page, per_page) = (%s, %s), esperado (%s, %s)", calls[0][0], calls[0][1], wantPage, wantPerPage)
			}
		})
	}
}
