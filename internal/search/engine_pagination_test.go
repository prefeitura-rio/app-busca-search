package search

import (
	"fmt"
	"math"
	"strings"
	"testing"

	v3 "github.com/prefeitura-rio/app-busca-search/internal/models/v3"
)

// DEV-1134: a página do conjunto filtrado é a fatia da lista; a que passa do fim (ou uma página
// absurda, que não pode estourar a conta do início) é a lista vazia, nunca nula.
func TestPageOfDocuments(t *testing.T) {
	docs := func(n int) []v3.Document {
		out := make([]v3.Document, n)
		for i := range out {
			out[i] = v3.Document{ID: fmt.Sprint(i + 1)}
		}
		return out
	}
	ids := func(ds []v3.Document) string {
		parts := make([]string, len(ds))
		for i, d := range ds {
			parts[i] = d.ID
		}
		return strings.Join(parts, ",")
	}

	tests := []struct {
		name             string
		n, page, perPage int
		want             string
	}{
		{"primeira página", 7, 1, 3, "1,2,3"},
		{"página do meio", 7, 2, 3, "4,5,6"},
		{"última página parcial", 7, 3, 3, "7"},
		{"última página cheia", 6, 2, 3, "4,5,6"},
		{"depois da última", 6, 3, 3, ""},
		{"página maior que a lista", 2, 1, 10, "1,2"},
		{"lista vazia", 0, 1, 10, ""},
		{"página enorme", 7, math.MaxInt, 3, ""},
		{"página enorme com página grande", 7, math.MaxInt, 100, ""},
		{"página zero", 7, 0, 3, ""},
		{"per_page zero", 7, 1, 0, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := pageOfDocuments(docs(tt.n), tt.page, tt.perPage)
			if got == nil {
				t.Fatal("a página veio nula, esperado lista (vazia, se for o caso)")
			}
			if ids(got) != tt.want {
				t.Errorf("página = [%s], esperado [%s]", ids(got), tt.want)
			}
		})
	}

	t.Run("lista nula também dá lista vazia", func(t *testing.T) {
		if got := pageOfDocuments(nil, 1, 10); got == nil || len(got) != 0 {
			t.Errorf("página = %#v, esperado lista vazia não nula", got)
		}
	})
}
