package query

import (
	"context"
	"reflect"
	"testing"
)

// DEV-1132: a expansão por sinônimos separa a query do cidadão (QueryString), que nunca leva os
// sinônimos, das buscas alternativas (a query reescrita com um sinônimo). ExpandedTerms segue
// trazendo tokens e sinônimos, como query.expanded da resposta.
func TestExpandSimple_QueryDoCidadaoEAlternativas(t *testing.T) {
	tests := []struct {
		name             string
		input            string
		wantQueryString  string
		wantExpandedTerm []string
		wantAlternatives []string
	}{
		{
			name:             "termo com sinônimos",
			input:            "matrícula",
			wantQueryString:  "matrícula",
			wantExpandedTerm: []string{"matrícula", "inscrição", "registro", "cadastro", "cadastramento"},
			wantAlternatives: []string{"inscrição", "registro", "cadastro", "cadastramento"},
		},
		{
			name:             "vários termos: o sinônimo troca só o termo dele",
			input:            "Matrícula Escolar 2026",
			wantQueryString:  "matrícula escolar 2026",
			wantExpandedTerm: []string{"matrícula", "escolar", "2026", "inscrição", "registro", "cadastro", "cadastramento", "estudante"},
			wantAlternatives: []string{
				"inscrição escolar 2026",
				"registro escolar 2026",
				"cadastro escolar 2026",
				"cadastramento escolar 2026",
				"matrícula estudante 2026",
			},
		},
		{
			name:             "frase inteira com sinônimo: o sinônimo substitui a query",
			input:            "imposto predial",
			wantQueryString:  "imposto predial",
			wantExpandedTerm: []string{"imposto", "predial", "iptu", "imposto territorial urbano", "imposto do imóvel", "imposto da casa"},
			wantAlternatives: []string{"iptu", "imposto territorial urbano", "imposto do imóvel", "imposto da casa"},
		},
		{
			name:             "limite de cinco sinônimos",
			input:            "pagar iptu",
			wantQueryString:  "pagar iptu",
			wantExpandedTerm: []string{"pagar", "iptu", "quitar", "liquidar", "efetuar pagamento", "pagar conta", "saldar"},
			wantAlternatives: []string{"quitar iptu", "liquidar iptu", "efetuar pagamento iptu", "pagar conta iptu", "saldar iptu"},
		},
		{
			name:             "stopwords ficam fora da query do cidadão",
			input:            "quero tirar a matrícula",
			wantQueryString:  "tirar matrícula",
			wantExpandedTerm: []string{"tirar", "matrícula", "emitir", "solicitar", "obter", "conseguir", "pedir"},
			wantAlternatives: []string{"emitir matrícula", "solicitar matrícula", "obter matrícula", "conseguir matrícula", "pedir matrícula"},
		},
		{
			name:             "sem sinônimo conhecido",
			input:            "xyz123",
			wantQueryString:  "xyz123",
			wantExpandedTerm: []string{"xyz123"},
			wantAlternatives: nil,
		},
		{
			name:             "só stopwords: busca tudo e não há o que alargar",
			input:            "como",
			wantQueryString:  "*",
			wantExpandedTerm: nil,
			wantAlternatives: nil,
		},
	}

	expander := NewExpander(nil, 5)
	parser := NewParser()

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := expander.ExpandSimple(parser.Parse(tt.input))

			if got.QueryString != tt.wantQueryString {
				t.Errorf("QueryString = %q, esperado %q", got.QueryString, tt.wantQueryString)
			}
			if !reflect.DeepEqual(got.ExpandedTerms, tt.wantExpandedTerm) {
				t.Errorf("ExpandedTerms = %q, esperado %q", got.ExpandedTerms, tt.wantExpandedTerm)
			}
			if !reflect.DeepEqual(got.Alternatives, tt.wantAlternatives) {
				t.Errorf("Alternatives = %q, esperado %q", got.Alternatives, tt.wantAlternatives)
			}
		})
	}
}

// DEV-1132: nenhuma alternativa repete a query do cidadão nem outra alternativa, que seriam
// buscas inúteis no mesmo lote.
func TestExpandSimple_AlternativasNaoRepetem(t *testing.T) {
	expander := NewExpander(nil, 5)
	parser := NewParser()

	for _, input := range []string{"matrícula", "matrícula inscrição", "documento certidão", "pagar conta", "vaga matrícula escola"} {
		parsed := parser.Parse(input)
		got := expander.ExpandSimple(parsed)

		seen := map[string]bool{got.QueryString: true}
		for _, alt := range got.Alternatives {
			if seen[alt] {
				t.Errorf("%q: alternativa %q repete a query do cidadão ou outra alternativa (%q)", input, alt, got.Alternatives)
			}
			seen[alt] = true
		}
		if len(got.Alternatives) > 5 {
			t.Errorf("%q: %d alternativas, esperado no máximo 5", input, len(got.Alternatives))
		}
	}
}

// DEV-1132: a variante Expand tem o mesmo contrato de ExpandSimple para query sem frase de
// sinônimo.
func TestExpand_MesmoContratoDeExpandSimple(t *testing.T) {
	expander := NewExpander(nil, 5)
	parsed := NewParser().Parse("matrícula escolar 2026")

	got := expander.Expand(context.Background(), parsed)
	want := expander.ExpandSimple(parsed)

	if !reflect.DeepEqual(got, want) {
		t.Errorf("Expand = %+v, esperado o mesmo de ExpandSimple (%+v)", got, want)
	}
}
