package handlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/prefeitura-rio/app-busca-search/internal/models"
)

func TestGetCategoriesRejectsInvalidPagination(t *testing.T) {
	const path = "/api/v1/categories?filter_category=Sa%C3%BAde&"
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
		{query: "page=9223372036854775808", param: "page"},
		{query: "page=2&page=abc", param: "page"},
		{query: "per_page=2&per_page=abc", param: "per_page"},
		{query: "page=2&page=0", param: "page"},
		{query: "per_page=2&per_page=101", param: "per_page"},
		{query: "page=0", param: "page"},
		{query: "per_page=0", param: "per_page"},
		{query: "per_page=101", param: "per_page"},
	}
	for _, tt := range tests {
		t.Run(tt.query, func(t *testing.T) {
			backend := newFakeTypesense(t)
			router := publicRouter(backend)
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
			if calls := len(backend.recorded()); calls != 0 {
				t.Errorf("Typesense recebeu %d buscas, esperado nenhuma", calls)
			}
		})
	}
}

func TestGetCategoriesUsesRequestedPaginationOrDefaults(t *testing.T) {
	const path = "/api/v1/categories?filter_category=Sa%C3%BAde"
	tests := []struct {
		name    string
		query   string
		page    int
		perPage int
	}{
		{name: "ambos omitidos", page: 1, perPage: 10},
		{name: "só per_page informado", query: "&per_page=2", page: 1, perPage: 2},
		{name: "só page informado", query: "&page=2", page: 2, perPage: 10},
		{name: "ambos válidos", query: "&page=3&per_page=100", page: 3, perPage: 100},
		{name: "parâmetros codificados", query: "&%70age=%32&per%5Fpage=%34", page: 2, perPage: 4},
		{name: "repetidos válidos usam o primeiro", query: "&page=2&page=3&per_page=4&per_page=5", page: 2, perPage: 4},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			router := publicRouter(newFakeTypesense(t))
			w := httptest.NewRecorder()

			router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, path+tt.query, nil))

			if w.Code != http.StatusOK {
				t.Fatalf("status = %d, esperado 200; corpo: %s", w.Code, w.Body.String())
			}
			var body models.CategoryResponse
			if err := json.NewDecoder(w.Body).Decode(&body); err != nil {
				t.Fatalf("resposta não é JSON: %v", err)
			}
			got := body.FilteredCategory
			if got == nil {
				t.Fatal("resposta sem filtered_category")
			}
			if got.Page != tt.page || got.PerPage != tt.perPage {
				t.Errorf("(page, per_page) = (%d, %d), esperado (%d, %d)", got.Page, got.PerPage, tt.page, tt.perPage)
			}
		})
	}
}
