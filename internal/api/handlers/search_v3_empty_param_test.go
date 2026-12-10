package handlers

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	v3 "github.com/prefeitura-rio/app-busca-search/internal/models/v3"
)

// DEV-1063: is_free= (presente e vazio) equivale a is_free ausente: o binding do gin lia o
// valor vazio de um *bool como false e a busca virava is_free:=false (só os pagos).
func TestSearchV3EmptyParam_IsFreeVazioDevolveOTotalSemFiltro(t *testing.T) {
	f := newFilterSchemaTypesense(t, true)

	all := searchV3Total(t, getSearchV3(t, f, ""))
	empty := searchV3Total(t, getSearchV3(t, f, "is_free="))
	paid := searchV3Total(t, getSearchV3(t, f, "is_free=false"))

	if empty != all {
		t.Errorf("is_free= devolveu %d resultados, esperado o total da busca sem is_free (%d)", empty, all)
	}
	if paid == all {
		t.Errorf("is_free=false devolveu %d resultados, igual ao total sem filtro: o filtro de pagos deixou de valer", paid)
	}
	if paid != 2 {
		t.Errorf("is_free=false devolveu %d resultados, esperado 2 (os pagos)", paid)
	}

	got := f.recorded()
	if len(got) != 3 || strings.Join(got[1], " && ") != "status:=1" {
		t.Errorf("filter_by das buscas = %v; a de is_free= devia ser só status:=1", got)
	}
}

// DEV-1063: o valor vazio vale como ausente também ao lado de outros filtros e do modo.
func TestSearchV3EmptyParam_VazioNaoAlteraOsDemaisFiltros(t *testing.T) {
	tests := []struct {
		name  string
		query string
		want  []string
	}{
		{"is_free= com category", "is_free=&category=Tributos", []string{"status:=1", "tema_geral:=`Tributos`"}},
		{"is_free= com is_free=true repetido", "is_free=&is_free=true", []string{"is_free:=true", "status:=1"}},
		{"is_free=true com is_free= repetido", "is_free=true&is_free=", []string{"is_free:=true", "status:=1"}},
		{"is_free= com expand, recency e typos vazios", "is_free=&expand=&recency=&typos=", []string{"status:=1"}},
		{"digital= vazio não é filtro", "digital=&is_free=true", []string{"is_free:=true", "status:=1"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFilterSchemaTypesense(t, true)
			w := getSearchV3(t, f, tt.query)
			if w.Code != http.StatusOK {
				t.Fatalf("status %d, esperado 200; corpo: %s", w.Code, w.Body.String())
			}
			got := f.recorded()
			if len(got) != 1 || strings.Join(got[0], " && ") != strings.Join(tt.want, " && ") {
				t.Errorf("filter_by = %v, esperado %v", got, tt.want)
			}
		})
	}
}

// DEV-1063: digital= (vazio) é ausente, não "digital=false": só a presença de um valor é um
// filtro sem campo indexado (400, DEV-1055).
func TestSearchV3EmptyParam_DigitalVazioNaoRespondeUm400(t *testing.T) {
	f := newFilterSchemaTypesense(t, true)

	if w := getSearchV3(t, f, "digital="); w.Code != http.StatusOK {
		t.Errorf("digital= respondeu %d, esperado 200 (parâmetro vazio equivale a ausente); corpo: %s", w.Code, w.Body.String())
	}
	if w := getSearchV3(t, f, "digital=false"); w.Code != http.StatusBadRequest {
		t.Errorf("digital=false respondeu %d, esperado 400 (filtro sem campo indexado)", w.Code)
	}
}

// DEV-1063: typos= (vazio) usa o padrão do modo (2 em human, 1 em agent) e não o typos=0
// (busca exata) que o binding do gin lia para um *int vazio.
func TestSearchV3EmptyParam_TyposVazioUsaOPadraoDoModo(t *testing.T) {
	tests := []struct {
		name  string
		extra string
		want  string
	}{
		{"typos= no modo human", "typos=", "2"},
		{"typos= no modo agent", "mode=agent&typos=", "1"},
		{"typos=0 continua exato", "typos=0", "0"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newCacheFakeTypesense(t)
			r := cacheSearchRouter(f)

			searchTotal(t, r, baseQuery(tt.extra, 46))

			f.mu.Lock()
			defer f.mu.Unlock()
			if len(f.typos) != 1 || f.typos[0] != tt.want {
				t.Errorf("num_typos = %#v, esperado [%q]", f.typos, tt.want)
			}
		})
	}
}

// DEV-1063: parâmetro opcional vazio é o padrão do modo: a busca reaproveita a entrada de
// cache da busca sem o parâmetro (a chave usa o valor resolvido) em vez de virar expand=false,
// recency=false, typos=0 ou is_free=false.
func TestSearchV3EmptyParam_VazioReaproveitaOCacheDaBuscaSemOParametro(t *testing.T) {
	for _, extra := range []string{"expand=", "recency=", "typos=", "is_free=", "digital=", "expand=&recency=&typos=&is_free=&digital="} {
		t.Run(extra, func(t *testing.T) {
			f := newCacheFakeTypesense(t)
			r := cacheSearchRouter(f)

			searchTotal(t, r, baseQuery("", 21))
			searchTotal(t, r, baseQuery(extra, 21))
			if f.calls() != 1 {
				t.Errorf("%d buscas no Typesense, esperado 1: %q equivale a parâmetro ausente", f.calls(), extra)
			}

			// O valor explícito continua valendo: expand=false é outra busca.
			searchTotal(t, r, baseQuery("expand=false", 21))
			if f.calls() != 2 {
				t.Errorf("%d buscas no Typesense, esperado 2: expand=false não é o padrão do modo human", f.calls())
			}
		})
	}
}

// DEV-1063: o binding da busca v3 deixa nil os opcionais vazios e conserva os informados;
// um valor que não é booleano continua sendo 400 (só o vazio vira ausente).
func TestSearchV3EmptyParam_BindingDeixaNilOsOpcionaisVazios(t *testing.T) {
	bind := func(rawQuery string) (v3.SearchRequest, error) {
		var req v3.SearchRequest
		r := httptest.NewRequest(http.MethodGet, "/api/v3/search?"+rawQuery, nil)
		err := searchV3QueryBinding{}.Bind(r, &req)
		return req, err
	}

	req, err := bind("q=certidao&type=keyword&expand=&recency=&typos=&is_free=&digital=")
	if err != nil {
		t.Fatalf("binding com opcionais vazios falhou: %v", err)
	}
	if req.Expand != nil || req.Recency != nil || req.Typos != nil || req.IsFree != nil || req.HasDigital != nil {
		t.Errorf("opcionais vazios devem ficar nil: expand=%v recency=%v typos=%v is_free=%v digital=%v",
			req.Expand, req.Recency, req.Typos, req.IsFree, req.HasDigital)
	}
	if err := req.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if !req.GetExpand() || !req.GetRecency() {
		t.Errorf("expand= e recency= devem valer o padrão do modo human (true), veio expand=%v recency=%v", req.GetExpand(), req.GetRecency())
	}

	req, err = bind("q=certidao&type=keyword&expand=false&recency=false&typos=0&is_free=false")
	if err != nil {
		t.Fatalf("binding com opcionais informados falhou: %v", err)
	}
	if req.Expand == nil || *req.Expand || req.Recency == nil || *req.Recency ||
		req.Typos == nil || *req.Typos != 0 || req.IsFree == nil || *req.IsFree {
		t.Errorf("os valores informados devem ser conservados: %+v", req)
	}

	if _, err := bind("q=certidao&type=keyword&is_free=talvez"); err == nil {
		t.Error("is_free=talvez devia ser recusado (só o valor vazio equivale a ausente)")
	}
	if _, err := bind("type=keyword&is_free="); err == nil {
		t.Error("a query ausente devia continuar sendo recusada (binding:\"required\")")
	}
}

// DEV-1063: valor que não é booleano continua respondendo 400 pela rota.
func TestSearchV3EmptyParam_ValorInvalidoContinuaSendo400(t *testing.T) {
	f := newFilterSchemaTypesense(t, true)
	for _, query := range []string{"is_free=talvez", "expand=sim", "recency=2", "typos=muito"} {
		w := httptest.NewRecorder()
		filterSchemaRouter(f).ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v3/search?q=certidao&type=keyword&"+query, nil))
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s respondeu %d, esperado 400; corpo: %s", query, w.Code, w.Body.String())
		}
	}
	if got := f.recorded(); len(got) != 0 {
		t.Errorf("parâmetro inválido chegou ao Typesense: %v", got)
	}
}
