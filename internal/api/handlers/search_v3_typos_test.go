package handlers

import (
	"testing"
)

// DEV-1056: o parâmetro typos da rota (ou o padrão do modo, quando omitido) chega ao
// Typesense como num_typos em cada busca do multi_search. Antes a busca da v3 não o enviava e
// typos=0 devolvia o mesmo que typos=2.
func TestSearchV3_TyposChegaAoTypesenseComoNumTypos(t *testing.T) {
	tests := []struct {
		name  string
		extra string
		want  string
	}{
		{"typos=0", "typos=0", "0"},
		{"typos=1", "typos=1", "1"},
		{"typos=2", "typos=2", "2"},
		{"sem typos no modo human (padrão 2)", "", "2"},
		{"sem typos no modo agent (padrão 1)", "mode=agent", "1"},
		{"typos=0 no modo agent", "mode=agent&typos=0", "0"},
		{"typos=0 com expand=false", "expand=false&typos=0", "0"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newCacheFakeTypesense(t)
			r := cacheSearchRouter(f)

			searchTotal(t, r, baseQuery(tt.extra, 46))

			f.mu.Lock()
			defer f.mu.Unlock()
			if len(f.typos) != 1 {
				t.Fatalf("%d buscas no Typesense, esperado 1", len(f.typos))
			}
			if f.typos[0] != tt.want {
				t.Errorf("num_typos = %#v, esperado %q", f.typos[0], tt.want)
			}
		})
	}
}

// DEV-1056: typos diferentes são buscas diferentes (a chave do cache já os separa, DEV-1054):
// a segunda não recebe a resposta guardada da primeira e leva o próprio num_typos.
func TestSearchV3_TyposDiferentesNaoCompartilhamCache(t *testing.T) {
	f := newCacheFakeTypesense(t)
	r := cacheSearchRouter(f)

	searchTotal(t, r, baseQuery("typos=0", 46))
	searchTotal(t, r, baseQuery("typos=2", 46))

	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.typos) != 2 || f.typos[0] != "0" || f.typos[1] != "2" {
		t.Errorf("num_typos das buscas = %#v, esperado [\"0\" \"2\"]", f.typos)
	}
}
