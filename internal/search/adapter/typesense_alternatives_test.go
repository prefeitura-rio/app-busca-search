package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	v3 "github.com/prefeitura-rio/app-busca-search/internal/models/v3"
)

// scriptedMultiSearch devolve um adapter apontado para um Typesense falso que registra as
// buscas de cada /multi_search e responde com o que respond monta a partir delas, uma resposta
// por busca, na ordem do lote.
func scriptedMultiSearch(t *testing.T, respond func(searches []map[string]interface{}) []string) (*TypesenseAdapter, func() []map[string]interface{}) {
	t.Helper()
	var mu sync.Mutex
	var captured []map[string]interface{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Searches []map[string]interface{} `json:"searches"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("corpo do multi_search inválido: %v", err)
		}
		mu.Lock()
		captured = body.Searches
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"results":[`+strings.Join(respond(body.Searches), ",")+`]}`)
	}))
	t.Cleanup(server.Close)
	return NewTypesenseAdapter(nil, server.URL, "test-key"), func() []map[string]interface{} {
		mu.Lock()
		defer mu.Unlock()
		return captured
	}
}

func hitsJSON(ids ...string) string {
	hits := make([]string, len(ids))
	for i, id := range ids {
		hits[i] = fmt.Sprintf(`{"document":{"id":%q},"text_match":%d}`, id, 100+i)
	}
	return fmt.Sprintf(`{"found":%d,"hits":[%s]}`, len(ids), strings.Join(hits, ","))
}

func hitIDs(r *SearchResult) []string {
	ids := make([]string, 0, len(r.Hits))
	for _, h := range r.Hits {
		ids = append(ids, hitID(h))
	}
	return ids
}

func searchWithAlternatives(a *TypesenseAdapter, collections, alternatives []string, searchType v3.SearchType, embedding []float32) (map[string]*SearchResult, error) {
	config := v3.DefaultHumanConfig()
	config.NumTypos = 0
	return a.MultiCollectionSearchWithAlternatives(context.Background(), collections, "matrícula", alternatives, embedding, config, searchType, 1, 10, map[string]interface{}{"status": 1})
}

func captureLogs(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	original := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(original) })
	return &logs
}

// DEV-1132: o lote leva a busca da query do cidadão de cada collection primeiro e, depois, uma
// busca por alternativa em cada collection. A busca vetorial só vai na principal; todas levam os
// mesmos filtros, campos e typos.
func TestMultiCollectionSearchWithAlternatives_MontaOLote(t *testing.T) {
	a, searches := scriptedMultiSearch(t, func(s []map[string]interface{}) []string {
		out := make([]string, len(s))
		for i := range out {
			out[i] = `{"found":0,"hits":[]}`
		}
		return out
	})

	if _, err := searchWithAlternatives(a, []string{"a", "b"}, []string{"inscrição", "registro"}, v3.SearchTypeHybrid, []float32{0.1, 0.2}); err != nil {
		t.Fatalf("MultiCollectionSearchWithAlternatives: %v", err)
	}

	type sent struct{ collection, q string }
	var got []sent
	for _, s := range searches() {
		got = append(got, sent{s["collection"].(string), s["q"].(string)})
	}
	want := []sent{{"a", "matrícula"}, {"b", "matrícula"}, {"a", "inscrição"}, {"b", "inscrição"}, {"a", "registro"}, {"b", "registro"}}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("buscas do lote = %v, esperado %v", got, want)
	}

	for i, s := range searches() {
		_, hasVector := s["vector_query"]
		if mainSearch := i < 2; hasVector != mainSearch {
			t.Errorf("busca %d (%v %q): vector_query presente = %v, esperado %v", i, s["collection"], s["q"], hasVector, mainSearch)
		}
		if s["num_typos"] != "0" || s["filter_by"] != "status:=1" || s["query_by"] == nil || s["query_by_weights"] == nil || s["per_page"] != float64(10) || s["page"] != float64(1) {
			t.Errorf("busca %d (%v %q) sem os mesmos parâmetros da principal: %v", i, s["collection"], s["q"], s)
		}
	}
}

// DEV-1132: os hits da alternativa acrescentam os serviços que a principal não achou, sem
// repetir nenhum e sem trocar o hit que a principal já trouxe; o total acompanha.
func TestMultiCollectionSearchWithAlternatives_SomaOsServicosQueAPrincipalNaoAchou(t *testing.T) {
	a, _ := scriptedMultiSearch(t, func([]map[string]interface{}) []string {
		return []string{
			hitsJSON("x1", "x2"),       // principal em a
			hitsJSON("y1"),             // principal em b
			hitsJSON("x2", "x3"),       // alternativa 1 em a: x2 já veio
			hitsJSON("y1", "y2"),       // alternativa 1 em b
			hitsJSON("x3", "x4", "x1"), // alternativa 2 em a: x3 já veio da alternativa 1
			`{"found":0,"hits":[]}`,    // alternativa 2 em b
		}
	})

	results, err := searchWithAlternatives(a, []string{"a", "b"}, []string{"inscrição", "registro"}, v3.SearchTypeKeyword, nil)
	if err != nil {
		t.Fatalf("MultiCollectionSearchWithAlternatives: %v", err)
	}

	if got := strings.Join(hitIDs(results["a"]), ","); got != "x1,x2,x3,x4" {
		t.Errorf("hits de a = %s, esperado x1,x2,x3,x4 (principal primeiro, depois as alternativas, sem repetir)", got)
	}
	if got := strings.Join(hitIDs(results["b"]), ","); got != "y1,y2" {
		t.Errorf("hits de b = %s, esperado y1,y2", got)
	}
	if results["a"].TotalFound != 4 || results["b"].TotalFound != 2 {
		t.Errorf("totais = a:%d b:%d, esperado a:4 b:2 (o da principal mais os serviços acrescentados)", results["a"].TotalFound, results["b"].TotalFound)
	}

	// x2 veio da principal (text_match 101): o da alternativa (100) não o substitui.
	for _, h := range results["a"].Hits {
		if hitID(h) == "x2" && (h.TextMatch == nil || *h.TextMatch != 101) {
			t.Errorf("hit x2 = %+v, esperado o da busca principal (text_match 101)", h)
		}
	}
}

// DEV-1132: sem alternativas, ou na busca semântica (q="*", sem termo a alargar), o lote e o
// resultado são os da busca de sempre.
func TestMultiCollectionSearchWithAlternatives_SemAlternativasOuSemantica(t *testing.T) {
	for _, tt := range []struct {
		name         string
		alternatives []string
		searchType   v3.SearchType
		embedding    []float32
	}{
		{"sem alternativas", nil, v3.SearchTypeKeyword, nil},
		{"alternativa igual à principal", []string{"matrícula", ""}, v3.SearchTypeKeyword, nil},
		{"busca semântica", []string{"inscrição"}, v3.SearchTypeSemantic, []float32{0.1, 0.2}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			a, searches := scriptedMultiSearch(t, func(s []map[string]interface{}) []string {
				out := make([]string, len(s))
				for i := range out {
					out[i] = hitsJSON("x1")
				}
				return out
			})

			results, err := searchWithAlternatives(a, []string{"a", "b"}, tt.alternatives, tt.searchType, tt.embedding)
			if err != nil {
				t.Fatalf("MultiCollectionSearchWithAlternatives: %v", err)
			}
			if got := len(searches()); got != 2 {
				t.Errorf("o lote levou %d buscas, esperado 2 (uma por collection)", got)
			}
			if results["a"].TotalFound != 1 || len(results["a"].Hits) != 1 {
				t.Errorf("resultado de a = %+v, esperado 1 hit", results["a"])
			}
		})
	}
}

// DEV-1132: a alternativa só amplia a busca. A que falha é ignorada, com log, e o que a
// principal achou continua; a falha da principal continua sendo erro.
func TestMultiCollectionSearchWithAlternatives_FalhaDeAlternativaNaoDerrubaABusca(t *testing.T) {
	t.Run("alternativa com erro: ignorada, com log", func(t *testing.T) {
		logs := captureLogs(t)
		a, _ := scriptedMultiSearch(t, func([]map[string]interface{}) []string {
			return []string{hitsJSON("x1"), `{"code":400,"error":"boom"}`, hitsJSON("x2")}
		})

		results, err := searchWithAlternatives(a, []string{"a"}, []string{"inscrição", "registro"}, v3.SearchTypeKeyword, nil)
		if err != nil {
			t.Fatalf("a falha de uma alternativa derrubou a busca: %v", err)
		}
		if got := strings.Join(hitIDs(results["a"]), ","); got != "x1,x2" {
			t.Errorf("hits de a = %s, esperado x1,x2 (a alternativa que falhou fica de fora, a outra entra)", got)
		}
		if !strings.Contains(logs.String(), "inscrição") || !strings.Contains(logs.String(), "boom") {
			t.Errorf("a alternativa que falhou não foi ao log: %q", logs.String())
		}
	})

	t.Run("principal com erro: a busca falha", func(t *testing.T) {
		a, _ := scriptedMultiSearch(t, func([]map[string]interface{}) []string {
			return []string{`{"code":400,"error":"boom"}`, hitsJSON("x2")}
		})

		if _, err := searchWithAlternatives(a, []string{"a"}, []string{"inscrição"}, v3.SearchTypeKeyword, nil); err == nil {
			t.Fatal("esperado erro: a busca principal falhou")
		}
	})

	t.Run("resposta com menos resultados que buscas: erro", func(t *testing.T) {
		a, _ := scriptedMultiSearch(t, func([]map[string]interface{}) []string {
			return []string{hitsJSON("x1")}
		})

		if _, err := searchWithAlternatives(a, []string{"a"}, []string{"inscrição"}, v3.SearchTypeKeyword, nil); err == nil {
			t.Fatal("esperado erro: o lote tinha 2 buscas e a resposta 1 resultado")
		}
	})
}

// DEV-1132: collection ausente do Typesense (404) continua fora da busca, e as alternativas dela,
// que falhariam do mesmo jeito, nem entram no log como falha.
func TestMultiCollectionSearchWithAlternatives_CollectionAusenteNaoPoluiOLog(t *testing.T) {
	logs := captureLogs(t)
	const notFound = `{"code":404,"error":"Not found."}`
	a, _ := scriptedMultiSearch(t, func([]map[string]interface{}) []string {
		return []string{notFound, hitsJSON("x1"), notFound, hitsJSON("x2")}
	})

	results, err := searchWithAlternatives(a, []string{"ausente", "b"}, []string{"inscrição"}, v3.SearchTypeKeyword, nil)
	if err != nil {
		t.Fatalf("MultiCollectionSearchWithAlternatives: %v", err)
	}
	if got := len(results["ausente"].Hits); got != 0 {
		t.Errorf("a collection ausente devolveu %d hits, esperado nenhum", got)
	}
	if got := strings.Join(hitIDs(results["b"]), ","); got != "x1,x2" {
		t.Errorf("hits de b = %s, esperado x1,x2", got)
	}
	if strings.Contains(logs.String(), "busca alternativa") {
		t.Errorf("a alternativa da collection ausente foi ao log como falha: %q", logs.String())
	}
}
