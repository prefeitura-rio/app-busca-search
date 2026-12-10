package v3

import (
	"errors"
	"math"
	"net/url"
	"reflect"
	"sort"
	"testing"
)

// DEV-1063: os parâmetros opcionais são os campos ponteiro da requisição (o binding do gin lê
// o valor vazio de um ponteiro como o zero do tipo). Um campo ponteiro novo entra na lista
// sozinho; este teste fixa o conjunto de hoje.
func TestOptionalQueryParams_SaoOsCamposPonteiroDaRequisicao(t *testing.T) {
	got := append([]string(nil), OptionalQueryParams()...)
	sort.Strings(got)
	want := []string{"digital", "expand", "is_free", "recency", "typos"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("OptionalQueryParams() = %v, esperado %v", got, want)
	}
}

func TestWithoutEmptyOptionalParams(t *testing.T) {
	tests := []struct {
		name string
		in   url.Values
		want url.Values
	}{
		{"opcionais vazios saem", url.Values{"is_free": {""}, "expand": {""}, "recency": {""}, "typos": {""}, "digital": {""}}, url.Values{}},
		{"opcional informado fica", url.Values{"is_free": {"false"}, "typos": {"0"}}, url.Values{"is_free": {"false"}, "typos": {"0"}}},
		{"vazio repetido com valor: o valor vale", url.Values{"is_free": {"", "true"}}, url.Values{"is_free": {"true"}}},
		{"valor repetido com vazio: o valor vale", url.Values{"is_free": {"true", ""}}, url.Values{"is_free": {"true"}}},
		{"parâmetros que não são opcionais ficam como vieram", url.Values{"q": {""}, "category": {""}, "page": {""}}, url.Values{"q": {""}, "category": {""}, "page": {""}}},
		{"espaço não é vazio (continua inválido para o binding)", url.Values{"is_free": {" "}}, url.Values{"is_free": {" "}}},
		{"sem parâmetros", url.Values{}, url.Values{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			original := cloneValues(tt.in)
			got := WithoutEmptyOptionalParams(tt.in)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("WithoutEmptyOptionalParams(%v) = %v, esperado %v", tt.in, got, tt.want)
			}
			if !reflect.DeepEqual(tt.in, original) {
				t.Errorf("a query original foi alterada: %v, era %v", tt.in, original)
			}
		})
	}
}

func cloneValues(v url.Values) url.Values {
	out := make(url.Values, len(v))
	for k, vs := range v {
		out[k] = append([]string(nil), vs...)
	}
	return out
}

// DEV-1134: o threshold é um score de 0 a 1. Fora do intervalo (e NaN, que não é menor nem
// maior que nada) a requisição é recusada com ErrInvalidThreshold, em vez de virar uma busca
// que filtra tudo, ou nada, sem aviso.
func TestSearchRequestValidate_Threshold(t *testing.T) {
	tests := []struct {
		name      string
		threshold float64
		valid     bool
	}{
		{"ausente (zero)", 0, true},
		{"meio do intervalo", 0.3, true},
		{"limite superior", 1, true},
		{"logo abaixo do limite superior", math.Nextafter(1, 0), true},
		{"logo acima do limite superior", math.Nextafter(1, 2), false},
		{"dois", 2, false},
		{"muito acima", 1e9, false},
		{"negativo", -0.1, false},
		{"menos zero", math.Copysign(0, -1), true},
		{"NaN", math.NaN(), false},
		{"infinito", math.Inf(1), false},
		{"menos infinito", math.Inf(-1), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := &SearchRequest{Query: "iptu", Type: SearchTypeKeyword, Threshold: tt.threshold}
			err := req.Validate()
			if tt.valid {
				if err != nil {
					t.Errorf("Validate com threshold %v = %v, esperado nil", tt.threshold, err)
				}
				return
			}
			if !errors.Is(err, ErrInvalidThreshold) {
				t.Errorf("Validate com threshold %v = %v, esperado ErrInvalidThreshold", tt.threshold, err)
			}
		})
	}
}
