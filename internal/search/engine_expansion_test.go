package search

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"unicode"

	v3 "github.com/prefeitura-rio/app-busca-search/internal/models/v3"
	"github.com/prefeitura-rio/app-busca-search/internal/search/adapter"
)

// expansionDoc é um serviço da collection do Typesense falso.
type expansionDoc struct {
	id     string
	titulo string
	resumo string
}

// expansionTypesense é um Typesense falso que reproduz o que torna a expansão em string única
// um estreitamento: o Typesense exige todos os termos da query (AND) e só descarta termos, da
// direita para a esquerda, enquanto não acha nenhum resultado (drop_tokens_threshold = 1). Um
// termo casa com a palavra inteira, no título ou no resumo. Cada busca do multi_search responde
// sozinha, como no Typesense.
type expansionTypesense struct {
	mu       sync.Mutex
	docs     []expansionDoc
	searches []map[string]interface{}
	server   *httptest.Server
}

func newExpansionTypesense(t *testing.T, docs []expansionDoc) *expansionTypesense {
	t.Helper()
	f := &expansionTypesense{docs: docs}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Searches []map[string]interface{} `json:"searches"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		results := make([]string, 0, len(body.Searches))
		for _, s := range body.Searches {
			f.mu.Lock()
			f.searches = append(f.searches, s)
			f.mu.Unlock()
			q, _ := s["q"].(string)
			results = append(results, f.respond(q))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"results":[%s]}`, strings.Join(results, ","))
	}))
	t.Cleanup(f.server.Close)
	return f
}

func expansionWords(text string) map[string]bool {
	words := map[string]bool{}
	for _, w := range strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		words[w] = true
	}
	return words
}

// match devolve os serviços que contêm todos os termos de q, descartando o último termo
// enquanto nenhum serviço casa.
func (f *expansionTypesense) match(q string) []expansionDoc {
	if q == "*" {
		return f.docs
	}
	tokens := strings.Fields(strings.ToLower(q))
	for n := len(tokens); n >= 1; n-- {
		var found []expansionDoc
		for _, d := range f.docs {
			words := expansionWords(d.titulo + " " + d.resumo)
			all := true
			for _, token := range tokens[:n] {
				if !words[token] {
					all = false
					break
				}
			}
			if all {
				found = append(found, d)
			}
		}
		if len(found) > 0 {
			return found
		}
	}
	return nil
}

func (f *expansionTypesense) respond(q string) string {
	found := f.match(q)
	hits := make([]string, 0, len(found))
	for _, d := range found {
		doc, _ := json.Marshal(map[string]interface{}{
			"id":             d.id,
			"nome_servico":   d.titulo,
			"resumo":         d.resumo,
			"status":         1,
			"tema_geral":     "Teste",
			"last_update":    1,
			"search_content": "",
		})
		hits = append(hits, fmt.Sprintf(`{"document":%s,"text_match":100000}`, doc))
	}
	return fmt.Sprintf(`{"found":%d,"hits":[%s]}`, len(found), strings.Join(hits, ","))
}

func (f *expansionTypesense) recorded() []map[string]interface{} {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]map[string]interface{}(nil), f.searches...)
}

func newExpansionEngine(f *expansionTypesense) *Engine {
	return NewEngine(
		adapter.NewTypesenseAdapter(nil, f.server.URL, "test-key"),
		nil, // sem Gemini: type=hybrid e type=ai caem para keyword
		nil,
		nil,
		map[string]*v3.CollectionConfig{"prefrio_services_base": v3.DefaultPrefRioConfig()},
		"prefrio_services_base",
	)
}

func searchWith(t *testing.T, f *expansionTypesense, q string, expand bool) *v3.SearchResponse {
	t.Helper()
	typos := 0
	req := &v3.SearchRequest{Query: q, Type: v3.SearchTypeKeyword, PerPage: 50, Typos: &typos, Expand: &expand}
	resp, err := newExpansionEngine(f).Search(context.Background(), req)
	if err != nil {
		t.Fatalf("Search(%q, expand=%v): %v", q, expand, err)
	}
	return resp
}

func resultIDs(resp *v3.SearchResponse) []string {
	ids := make([]string, 0, len(resp.Results))
	for _, d := range resp.Results {
		ids = append(ids, d.ID)
	}
	sort.Strings(ids)
	return ids
}

func contains(ids []string, id string) bool {
	for _, got := range ids {
		if got == id {
			return true
		}
	}
	return false
}

// DEV-1132: os 7 termos da issue. Para cada um o serviço do Typesense falso tem: um que só
// contém o termo (a busca sem expansão o acha), um que contém o termo e o 1º sinônimo (é o que
// sobrava quando os sinônimos viravam uma string só, porque o Typesense exigia todos os termos)
// e um que só contém um sinônimo.
func TestExpansao_NuncaPerdeServicoDaBuscaSemExpansao(t *testing.T) {
	terms := []struct {
		term       string
		synonym    string // 1º sinônimo, junto do termo
		onlySynony string // sinônimo sozinho
	}{
		{"matrícula", "inscrição", "cadastramento"},
		{"multa", "penalidade", "infração"},
		{"alvará", "licença", "autorização"},
		{"cachorro", "animal", "gato"},
		{"escola", "colégio", "unidade escolar"},
		{"lixo", "coleta", "entulho"},
		{"certidão", "documento", "atestado"},
	}

	for _, tt := range terms {
		t.Run(tt.term, func(t *testing.T) {
			f := newExpansionTypesense(t, []expansionDoc{
				{id: "so-termo", titulo: "Serviço de " + tt.term, resumo: "Informações gerais"},
				{id: "termo-e-sinonimo", titulo: "Serviço de " + tt.term, resumo: "Também " + tt.synonym},
				{id: "so-sinonimo", titulo: "Serviço de " + tt.onlySynony, resumo: "Informações gerais"},
				{id: "sem-relacao", titulo: "Serviço de outra coisa", resumo: "Informações gerais"},
			})

			without := resultIDs(searchWith(t, f, tt.term, false))
			with := resultIDs(searchWith(t, f, tt.term, true))

			if strings.Join(without, ",") != "so-termo,termo-e-sinonimo" {
				t.Fatalf("a busca sem expansão deveria achar os dois serviços do termo, achou %v", without)
			}
			for _, id := range without {
				if !contains(with, id) {
					t.Errorf("expand=true perdeu o serviço %q que expand=false achou: %v (sem expansão: %v)", id, with, without)
				}
			}
			if !contains(with, "so-sinonimo") {
				t.Errorf("expand=true deveria acrescentar o serviço que só casa com o sinônimo %q: %v", tt.onlySynony, with)
			}
			if contains(with, "sem-relacao") {
				t.Errorf("expand=true trouxe um serviço sem relação com o termo nem com os sinônimos: %v", with)
			}
		})
	}
}

// DEV-1132: o título exato e o parcial recebem o boost com a expansão ligada, porque o boost
// compara o título com a query do cidadão, não com a string dos sinônimos.
func TestExpansao_BoostDeTituloUsaAQueryDoCidadao(t *testing.T) {
	f := newExpansionTypesense(t, []expansionDoc{
		{id: "exato", titulo: "Matrícula Escolar 2026", resumo: "Matrícula na rede municipal"},
		{id: "parcial", titulo: "IPTU – Certidão de Situação Fiscal e Enfitêutica", resumo: "Certidão do imóvel"},
		{id: "sem-boost", titulo: "Pagamento do IPTU", resumo: "Certidão não é o assunto"},
	})

	score := func(resp *v3.SearchResponse, id string) float64 {
		t.Helper()
		for _, d := range resp.Results {
			if d.ID == id {
				return d.Score.Hybrid
			}
		}
		t.Fatalf("serviço %q fora do resultado: %v", id, resultIDs(resp))
		return 0
	}

	for _, expand := range []bool{false, true} {
		exact := searchWith(t, f, "Matrícula Escolar 2026", expand)
		if got := score(exact, "exato"); got != 1.3 {
			t.Errorf("expand=%v: score.hybrid do título exato = %v, esperado 1.3", expand, got)
		}

		partial := searchWith(t, f, "certidão", expand)
		if got := score(partial, "parcial"); got != 1.15 {
			t.Errorf("expand=%v: score.hybrid do título que contém a query = %v, esperado 1.15", expand, got)
		}
		if got := score(partial, "sem-boost"); got != 1.0 {
			t.Errorf("expand=%v: score.hybrid de quem não tem a query no título = %v, esperado 1", expand, got)
		}
	}
}

// DEV-1132: o que a expansão acrescenta vem depois do que a query do cidadão achou, e
// query.expanded continua trazendo os termos expandidos.
func TestExpansao_SinonimoVemDepoisEQueryExpandedNaoMuda(t *testing.T) {
	f := newExpansionTypesense(t, []expansionDoc{
		{id: "so-sinonimo", titulo: "Cadastramento de vagas", resumo: "Vagas"},
		{id: "so-termo", titulo: "Matrícula de alunos", resumo: "Alunos"},
	})

	resp := searchWith(t, f, "matrícula", true)

	if got := resultIDs(resp); strings.Join(got, ",") != "so-sinonimo,so-termo" {
		t.Fatalf("resultado = %v, esperado os dois serviços", got)
	}
	if resp.Results[0].ID != "so-termo" {
		t.Errorf("a ordem deveria manter o serviço da query do cidadão antes do de sinônimo, veio %q primeiro", resp.Results[0].ID)
	}
	want := []string{"matrícula", "inscrição", "registro", "cadastro", "cadastramento"}
	if strings.Join(resp.Query.Expanded, ",") != strings.Join(want, ",") {
		t.Errorf("query.expanded = %v, esperado %v", resp.Query.Expanded, want)
	}
	if resp.Pagination.Total != 2 {
		t.Errorf("pagination.total = %d, esperado 2", resp.Pagination.Total)
	}
}

// DEV-1132: a busca principal do multi_search é a query do cidadão, igual à de expand=false, e
// cada sinônimo é uma busca à parte com os mesmos filtros e typos.
func TestExpansao_MultiSearchLevaAQueryDoCidadaoEUmaBuscaPorSinonimo(t *testing.T) {
	f := newExpansionTypesense(t, nil)

	searchWith(t, f, "matrícula escolar 2026", false)
	searchWith(t, f, "matrícula escolar 2026", true)

	var queries []string
	for _, s := range f.recorded() {
		queries = append(queries, s["q"].(string))
		if s["num_typos"] != "0" || s["filter_by"] != "status:=1" {
			t.Errorf("busca %q: num_typos = %v, filter_by = %v, esperado 0 e status:=1", s["q"], s["num_typos"], s["filter_by"])
		}
	}
	want := []string{
		"matrícula escolar 2026", // expand=false
		"matrícula escolar 2026", // expand=true: a principal
		"inscrição escolar 2026",
		"registro escolar 2026",
		"cadastro escolar 2026",
		"cadastramento escolar 2026",
		"matrícula estudante 2026",
	}
	if strings.Join(queries, "|") != strings.Join(want, "|") {
		t.Errorf("buscas enviadas ao Typesense:\n got %q\nwant %q", queries, want)
	}
}
