package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	v3 "github.com/prefeitura-rio/app-busca-search/internal/models/v3"
)

const missingSubcategoryMessage = "Could not find a filter field named `sub_categoria` in the schema."

// multiSearchWith devolve um adapter apontado para um Typesense falso que responde ao
// /multi_search com o corpo dado (HTTP 200, como o Typesense faz mesmo quando uma busca falha).
func multiSearchWith(t *testing.T, body string) *TypesenseAdapter {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(server.Close)
	return NewTypesenseAdapter(nil, server.URL, "test-key")
}

func runMultiSearch(a *TypesenseAdapter, collections []string, filters map[string]interface{}) (map[string]*SearchResult, error) {
	return a.MultiCollectionSearch(context.Background(), collections, "certidao", nil, v3.DefaultHumanConfig(), v3.SearchTypeKeyword, 1, 10, filters)
}

// DEV-1055: o erro de uma busca do multi_search (code/error no resultado) chega a quem
// chamou, com a collection e o código; antes virava um resultado vazio.
func TestMultiCollectionSearch_ErroDeUmaBuscaChegaAoChamador(t *testing.T) {
	a := multiSearchWith(t, `{"results":[{"found":1,"hits":[{"document":{"id":"x"}}]},{"code":400,"error":"boom"}]}`)

	results, err := runMultiSearch(a, []string{"a", "b"}, map[string]interface{}{"status": 1})
	if err == nil {
		t.Fatalf("esperado erro, veio %v", results)
	}
	var searchErr *SearchError
	if !errors.As(err, &searchErr) {
		t.Fatalf("erro %T (%v), esperado *SearchError", err, err)
	}
	if searchErr.Collection != "b" || searchErr.Code != 400 || searchErr.Message != "boom" {
		t.Errorf("SearchError = %+v, esperado collection b, code 400, mensagem boom", searchErr)
	}
}

// DEV-1055: resposta sem um resultado por busca não vira lista vazia em silêncio.
func TestMultiCollectionSearch_RespostaIncompletaEErro(t *testing.T) {
	a := multiSearchWith(t, `{"results":[]}`)
	if _, err := runMultiSearch(a, []string{"a"}, map[string]interface{}{"status": 1}); err == nil {
		t.Fatal("esperado erro para resposta sem resultados")
	}
}

// DEV-1055: sub_categoria ausente do schema é lista vazia (como as rotas de subcategoria),
// e só quando a busca de fato filtra por sub_categoria; qualquer outro erro continua erro.
func TestMultiCollectionSearch_SubcategoriaForaDoSchema(t *testing.T) {
	body := fmt.Sprintf(`{"results":[{"found":2,"hits":[]},{"code":400,"error":%q}]}`, missingSubcategoryMessage)

	t.Run("filtra por sub_categoria: lista vazia na collection sem o campo", func(t *testing.T) {
		a := multiSearchWith(t, body)
		results, err := runMultiSearch(a, []string{"com", "sem"}, map[string]interface{}{"status": 1, "sub_categoria": "IPTU"})
		if err != nil {
			t.Fatalf("erro inesperado: %v", err)
		}
		if results["com"].TotalFound != 2 || results["sem"] == nil || results["sem"].TotalFound != 0 || len(results["sem"].Hits) != 0 {
			t.Errorf("resultados = %+v, esperado com=2 e sem vazio", results)
		}
	})

	t.Run("não filtra por sub_categoria: o mesmo erro não é engolido", func(t *testing.T) {
		a := multiSearchWith(t, body)
		if _, err := runMultiSearch(a, []string{"com", "sem"}, map[string]interface{}{"status": 1}); err == nil {
			t.Fatal("esperado erro: a busca não filtrava por sub_categoria")
		}
	})

	t.Run("outro campo ausente continua erro", func(t *testing.T) {
		other := `{"results":[{"code":400,"error":"Could not find a filter field named ` + "`is_free`" + ` in the schema."}]}`
		a := multiSearchWith(t, other)
		if _, err := runMultiSearch(a, []string{"a"}, map[string]interface{}{"status": 1, "sub_categoria": "IPTU"}); err == nil {
			t.Fatal("esperado erro para campo is_free ausente")
		}
	})
}

// DEV-1055: collection configurada que não existe no Typesense (404 "Not found." no
// resultado daquela busca, como go-cursos em staging) não derruba a busca das outras: fica
// de fora, com log. Só quando nenhuma collection responde, ou quando outra busca falha de
// verdade, a busca vira erro.
func TestMultiCollectionSearch_CollectionInexistente(t *testing.T) {
	const notFound = `{"code":404,"error":"Not found."}`

	t.Run("uma collection ausente: as demais respondem e a ausente fica vazia, com log", func(t *testing.T) {
		var logs bytes.Buffer
		original := log.Writer()
		log.SetOutput(&logs)
		t.Cleanup(func() { log.SetOutput(original) })

		a := multiSearchWith(t, `{"results":[`+notFound+`,{"found":2,"hits":[{"document":{"id":"x"}}]}]}`)
		results, err := runMultiSearch(a, []string{"go-cursos", "prefrio_services_base"}, map[string]interface{}{"status": 1})
		if err != nil {
			t.Fatalf("erro inesperado: %v", err)
		}
		if got := results["prefrio_services_base"]; got == nil || got.TotalFound != 2 || len(got.Hits) != 1 {
			t.Errorf("collection existente = %+v, esperado total 2 e 1 hit", got)
		}
		if got := results["go-cursos"]; got == nil || got.TotalFound != 0 || len(got.Hits) != 0 {
			t.Errorf("collection ausente = %+v, esperado resultado vazio", got)
		}
		if !strings.Contains(logs.String(), "go-cursos") {
			t.Errorf("a collection ausente não foi ao log: %q", logs.String())
		}
	})

	t.Run("nenhuma collection responde: erro, não lista vazia", func(t *testing.T) {
		a := multiSearchWith(t, `{"results":[`+notFound+`,`+notFound+`]}`)
		_, err := runMultiSearch(a, []string{"go-cursos", "outra"}, map[string]interface{}{"status": 1})
		var searchErr *SearchError
		if !errors.As(err, &searchErr) {
			t.Fatalf("erro %T (%v), esperado *SearchError", err, err)
		}
		if searchErr.Code != http.StatusNotFound {
			t.Errorf("SearchError.Code = %d, esperado 404", searchErr.Code)
		}
	})

	t.Run("a ausência não esconde a falha de outra collection", func(t *testing.T) {
		a := multiSearchWith(t, `{"results":[`+notFound+`,{"code":400,"error":"boom"}]}`)
		_, err := runMultiSearch(a, []string{"go-cursos", "b"}, map[string]interface{}{"status": 1})
		var searchErr *SearchError
		if !errors.As(err, &searchErr) {
			t.Fatalf("erro %T (%v), esperado *SearchError", err, err)
		}
		if searchErr.Collection != "b" || searchErr.Code != http.StatusBadRequest {
			t.Errorf("SearchError = %+v, esperado collection b e code 400", searchErr)
		}
	})
}

// DEV-1055: o mesmo conjunto de filtros gera sempre o mesmo filter_by.
func TestBuildFilterBy_OrdemEstavel(t *testing.T) {
	a := NewTypesenseAdapter(nil, "http://typesense.test", "test-key")
	filters := map[string]interface{}{
		"status":        1,
		"tema_geral":    "Tributos",
		"sub_categoria": "IPTU",
		"orgao_gestor":  "1400",
		"is_free":       false,
	}
	want := "is_free:=false && orgao_gestor:=`1400` && status:=1 && sub_categoria:=`IPTU` && tema_geral:=`Tributos`"
	for i := 0; i < 50; i++ {
		if got := a.buildFilterBy(filters); got != want {
			t.Fatalf("filter_by = %q, esperado %q", got, want)
		}
	}
}

// capturingMultiSearch devolve um adapter apontado para um Typesense falso que registra o
// corpo de cada /multi_search e responde com um resultado vazio por busca do lote.
func capturingMultiSearch(t *testing.T) (*TypesenseAdapter, func() []map[string]interface{}) {
	t.Helper()
	var captured []map[string]interface{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Searches []map[string]interface{} `json:"searches"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("corpo do multi_search inválido: %v", err)
		}
		captured = body.Searches
		results := make([]string, len(body.Searches))
		for i := range results {
			results[i] = `{"found":0,"hits":[]}`
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"results":[`+strings.Join(results, ",")+`]}`)
	}))
	t.Cleanup(server.Close)
	return NewTypesenseAdapter(nil, server.URL, "test-key"), func() []map[string]interface{} { return captured }
}

func typosPtr(n int) *int { return &n }

// DEV-1056: typos (ou o padrão do modo, quando omitido) chega a cada busca textual do
// multi_search como num_typos. Antes a busca da v3 não o enviava e o Typesense aplicava a
// tolerância padrão dele (2), então typos=0 ainda casava termos com erro de digitação.
func TestMultiCollectionSearch_EnviaNumTypos(t *testing.T) {
	embedding := []float32{0.1, 0.2, 0.3}
	collections := []string{"a", "b"}

	tests := []struct {
		name       string
		mode       v3.SearchMode
		typos      *int
		searchType v3.SearchType
		want       string
	}{
		{"typos=0 (exato)", v3.SearchModeHuman, typosPtr(0), v3.SearchTypeKeyword, "0"},
		{"typos=1", v3.SearchModeHuman, typosPtr(1), v3.SearchTypeKeyword, "1"},
		{"typos=2", v3.SearchModeHuman, typosPtr(2), v3.SearchTypeKeyword, "2"},
		{"typos omitido no modo human: padrão 2", v3.SearchModeHuman, nil, v3.SearchTypeKeyword, "2"},
		{"typos omitido no modo agent: padrão 1", v3.SearchModeAgent, nil, v3.SearchTypeKeyword, "1"},
		{"typos=0 explícito vale também no modo agent", v3.SearchModeAgent, typosPtr(0), v3.SearchTypeKeyword, "0"},
		{"typos=2 explícito vale também no modo agent", v3.SearchModeAgent, typosPtr(2), v3.SearchTypeKeyword, "2"},
		{"typos acima de 2 é limitado a 2", v3.SearchModeHuman, typosPtr(9), v3.SearchTypeKeyword, "2"},
		{"typos negativo é limitado a 0", v3.SearchModeHuman, typosPtr(-3), v3.SearchTypeKeyword, "0"},
		{"hybrid: typos=0 acompanha a parte textual", v3.SearchModeHuman, typosPtr(0), v3.SearchTypeHybrid, "0"},
		{"ai: typos=1 acompanha a parte textual", v3.SearchModeHuman, typosPtr(1), v3.SearchTypeAI, "1"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a, searches := capturingMultiSearch(t)

			// Mesmo caminho do engine: validação, configuração do modo e ajustes do request.
			req := &v3.SearchRequest{Query: "iptuu", Type: tt.searchType, Mode: tt.mode, Typos: tt.typos}
			if err := req.Validate(); err != nil {
				t.Fatalf("Validate: %v", err)
			}
			config := v3.ConfigForMode(req.Mode)
			config.ApplyRequest(req)

			if _, err := a.MultiCollectionSearch(context.Background(), collections, "iptuu", embedding, config, req.Type, 1, 10, nil); err != nil {
				t.Fatalf("MultiCollectionSearch: %v", err)
			}

			got := searches()
			if len(got) != len(collections) {
				t.Fatalf("o multi_search levou %d buscas, esperado %d", len(got), len(collections))
			}
			for i, search := range got {
				if search["num_typos"] != tt.want {
					t.Errorf("busca %d (%v): num_typos = %#v, esperado %q", i, search["collection"], search["num_typos"], tt.want)
				}
			}
		})
	}
}

// DEV-1056: a busca semântica usa q="*" e não tem termo a tolerar: não leva num_typos.
func TestMultiCollectionSearch_SemanticaNaoEnviaNumTypos(t *testing.T) {
	a, searches := capturingMultiSearch(t)

	req := &v3.SearchRequest{Query: "iptuu", Type: v3.SearchTypeSemantic, Typos: typosPtr(0)}
	if err := req.Validate(); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	config := v3.ConfigForMode(req.Mode)
	config.ApplyRequest(req)

	if _, err := a.MultiCollectionSearch(context.Background(), []string{"a"}, "iptuu", []float32{0.1, 0.2}, config, req.Type, 1, 10, nil); err != nil {
		t.Fatalf("MultiCollectionSearch: %v", err)
	}

	got := searches()
	if len(got) != 1 {
		t.Fatalf("o multi_search levou %d buscas, esperado 1", len(got))
	}
	if _, present := got[0]["num_typos"]; present {
		t.Errorf("busca semântica levou num_typos = %#v, esperado ausente", got[0]["num_typos"])
	}
}

// DEV-1056: o adapter não repassa ao Typesense um valor fora de 0..2 (que ele recusaria com
// 400), mesmo que a configuração chegue sem passar pelo ApplyRequest.
func TestMultiCollectionSearch_NumTyposForaDaFaixaELimitado(t *testing.T) {
	for _, tt := range []struct {
		numTypos int
		want     string
	}{{-1, "0"}, {0, "0"}, {1, "1"}, {2, "2"}, {7, "2"}} {
		a, searches := capturingMultiSearch(t)
		config := v3.DefaultHumanConfig()
		config.NumTypos = tt.numTypos

		if _, err := a.MultiCollectionSearch(context.Background(), []string{"a"}, "iptu", nil, config, v3.SearchTypeKeyword, 1, 10, nil); err != nil {
			t.Fatalf("MultiCollectionSearch: %v", err)
		}
		got := searches()
		if len(got) != 1 || got[0]["num_typos"] != tt.want {
			t.Errorf("NumTypos=%d: num_typos = %#v, esperado %q", tt.numTypos, got, tt.want)
		}
	}
}

// DEV-1134: o resultado diz se o Typesense tem hits depois da página pedida (found acima de
// page*per_page) na busca principal ou em alguma alternativa; a busca com threshold, que lê
// todos os candidatos, continua nas páginas seguintes enquanto isso for verdade.
func TestMultiCollectionSearch_HasMoreDizSeHaPaginaSeguinte(t *testing.T) {
	hit := `{"document":{"id":"x"}}`
	search := func(t *testing.T, body string, alternatives []string, page, perPage int) map[string]*SearchResult {
		t.Helper()
		a := multiSearchWith(t, body)
		results, err := a.MultiCollectionSearchWithAlternatives(context.Background(), []string{"a"}, "certidao", alternatives, nil, v3.DefaultHumanConfig(), v3.SearchTypeKeyword, page, perPage, nil)
		if err != nil {
			t.Fatalf("erro inesperado: %v", err)
		}
		return results
	}

	tests := []struct {
		name    string
		body    string
		alts    []string
		page    int
		perPage int
		want    bool
	}{
		{"found cabe na página", `{"results":[{"found":10,"hits":[` + hit + `]}]}`, nil, 1, 10, false},
		{"found passa da página", `{"results":[{"found":11,"hits":[` + hit + `]}]}`, nil, 1, 10, true},
		{"última página", `{"results":[{"found":21,"hits":[` + hit + `]}]}`, nil, 3, 10, false},
		{"página do meio", `{"results":[{"found":21,"hits":[` + hit + `]}]}`, nil, 2, 10, true},
		{"sem resultados", `{"results":[{"found":0,"hits":[]}]}`, nil, 1, 10, false},
		{"found ausente", `{"results":[{"hits":[]}]}`, nil, 1, 10, false},
		{"página enorme não estoura", `{"results":[{"found":5,"hits":[]}]}`, nil, math.MaxInt, 10, false},
		{
			"principal cabe, alternativa passa",
			`{"results":[{"found":2,"hits":[` + hit + `]},{"found":30,"hits":[{"document":{"id":"y"}}]}]}`,
			[]string{"registro"}, 1, 10, true,
		},
		{
			"principal passa, alternativa cabe",
			`{"results":[{"found":30,"hits":[` + hit + `]},{"found":2,"hits":[{"document":{"id":"y"}}]}]}`,
			[]string{"registro"}, 1, 10, true,
		},
		{
			"principal e alternativa cabem",
			`{"results":[{"found":2,"hits":[` + hit + `]},{"found":3,"hits":[{"document":{"id":"y"}}]}]}`,
			[]string{"registro"}, 1, 10, false,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := search(t, tt.body, tt.alts, tt.page, tt.perPage)["a"].HasMore; got != tt.want {
				t.Errorf("HasMore = %v, esperado %v", got, tt.want)
			}
		})
	}
}
