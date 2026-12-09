package search

import (
	"errors"
	"reflect"
	"testing"

	v3 "github.com/prefeitura-rio/app-busca-search/internal/models/v3"
)

func boolRef(b bool) *bool { return &b }

// DEV-1055: os filtros da busca v3 usam os campos que existem no schema da collection
// (is_free e sub_categoria) e status:=1 entra sempre.
func TestBuildSearchFilters_UsaCamposDoSchema(t *testing.T) {
	tests := []struct {
		name string
		req  v3.SearchRequest
		want map[string]interface{}
	}{
		{"sem filtro", v3.SearchRequest{}, map[string]interface{}{"status": 1}},
		{"is_free=true", v3.SearchRequest{IsFree: boolRef(true)}, map[string]interface{}{"status": 1, "is_free": true}},
		{"is_free=false", v3.SearchRequest{IsFree: boolRef(false)}, map[string]interface{}{"status": 1, "is_free": false}},
		{"sub_category", v3.SearchRequest{SubCategory: "IPTU"}, map[string]interface{}{"status": 1, "sub_categoria": "IPTU"}},
		{
			"todos os filtros com campo no schema",
			v3.SearchRequest{Category: "Tributos", SubCategory: "IPTU", OrgaoGestor: "1400", IsFree: boolRef(true)},
			map[string]interface{}{"status": 1, "tema_geral": "Tributos", "sub_categoria": "IPTU", "orgao_gestor": "1400", "is_free": true},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := tt.req
			if got := buildSearchFilters(&req); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("buildSearchFilters = %v, esperado %v", got, tt.want)
			}
		})
	}
}

// DEV-1055: tempo_max e digital não têm campo indexado: Validate os recusa, e a busca
// nunca monta filtro por eles.
func TestSearchRequestValidate_FiltrosSemCampoIndexado(t *testing.T) {
	tests := []struct {
		name string
		mut  func(*v3.SearchRequest)
		want string
	}{
		{"tempo_max", func(r *v3.SearchRequest) { r.TempoMax = "imediato" }, "filtro não suportado: tempo_max"},
		{"digital=true", func(r *v3.SearchRequest) { r.HasDigital = boolRef(true) }, "filtro não suportado: digital"},
		{"digital=false", func(r *v3.SearchRequest) { r.HasDigital = boolRef(false) }, "filtro não suportado: digital"},
		{"os dois", func(r *v3.SearchRequest) { r.TempoMax = "1_dia"; r.HasDigital = boolRef(true) }, "filtro não suportado: tempo_max, digital"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := &v3.SearchRequest{Query: "iptu", Type: v3.SearchTypeKeyword}
			tt.mut(req)
			err := req.Validate()
			if !errors.Is(err, v3.ErrFilterNotSupported) {
				t.Fatalf("Validate = %v, esperado ErrFilterNotSupported", err)
			}
			if err.Error() != tt.want {
				t.Errorf("mensagem = %q, esperado %q", err.Error(), tt.want)
			}
			for _, field := range []string{"prazo", "canal_digital"} {
				if _, ok := buildSearchFilters(req)[field]; ok {
					t.Errorf("buildSearchFilters monta filtro por %s, campo que não existe no schema", field)
				}
			}
		})
	}

	t.Run("tempo_max vazio não conta como informado", func(t *testing.T) {
		req := &v3.SearchRequest{Query: "iptu", Type: v3.SearchTypeKeyword, TempoMax: ""}
		if err := req.Validate(); err != nil {
			t.Errorf("Validate = %v, esperado nil", err)
		}
	})
}
