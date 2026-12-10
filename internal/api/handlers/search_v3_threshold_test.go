package handlers

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
	v3 "github.com/prefeitura-rio/app-busca-search/internal/models/v3"
	"github.com/prefeitura-rio/app-busca-search/internal/search"
	"github.com/prefeitura-rio/app-busca-search/internal/search/adapter"
	"github.com/typesense/typesense-go/v3/typesense"
)

// typesenseMaxPerPage é o máximo de hits por página do Typesense (--max-per-page, padrão 250).
const typesenseMaxPerPage = 250

// pagedTypesense responde ao /multi_search como o Typesense de verdade pagina: devolve de cada
// collection só os hits de page e per_page da busca, com found igual ao total da collection, e
// recusa per_page acima do máximo dele. Registra cada busca recebida.
type pagedTypesense struct {
	hits map[string][]scoreTextHit
	// found, quando tem a collection, é o found que o Typesense responde no lugar do total de
	// hits dela (o de uma busca vetorial passa do que as páginas devolvem).
	found    map[string]int
	mu       sync.Mutex
	requests []pagedSearch
	server   *httptest.Server
}

type pagedSearch struct {
	collection, q string
	page, perPage int
}

func newPagedTypesense(t *testing.T, hits map[string][]scoreTextHit) *pagedTypesense {
	t.Helper()
	f := &pagedTypesense{hits: hits}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/multi_search" {
			http.Error(w, "rota inesperada: "+r.Method+" "+r.URL.Path, http.StatusNotFound)
			return
		}
		var body struct {
			Searches []map[string]interface{} `json:"searches"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		results := make([]string, 0, len(body.Searches))
		for _, s := range body.Searches {
			collection, _ := s["collection"].(string)
			q, _ := s["q"].(string)
			page, perPage := 1, 10
			if v, ok := s["page"].(float64); ok {
				page = int(v)
			}
			if v, ok := s["per_page"].(float64); ok {
				perPage = int(v)
			}
			f.mu.Lock()
			f.requests = append(f.requests, pagedSearch{collection: collection, q: q, page: page, perPage: perPage})
			f.mu.Unlock()

			if perPage > typesenseMaxPerPage {
				results = append(results, fmt.Sprintf(`{"code":400,"error":"Only upto %d hits can be fetched per page."}`, typesenseMaxPerPage))
				continue
			}

			all := f.hits[collection]
			start := min((page-1)*perPage, len(all))
			end := min(start+perPage, len(all))
			encoded := make([]string, 0, end-start)
			for _, hit := range all[start:end] {
				doc, _ := json.Marshal(map[string]interface{}{
					"id":           hit.id,
					"nome_servico": "Serviço " + hit.id,
					"tema_geral":   hit.category,
					"status":       1,
				})
				encoded = append(encoded, fmt.Sprintf(`{"document":%s,"text_match":%d}`, doc, hit.textMatch))
			}
			found := len(all)
			if override, ok := f.found[collection]; ok {
				found = override
			}
			results = append(results, fmt.Sprintf(`{"found":%d,"hits":[%s]}`, found, strings.Join(encoded, ",")))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"results":[%s]}`, strings.Join(results, ","))
	}))
	t.Cleanup(f.server.Close)
	return f
}

// sent devolve as buscas que o Typesense recebeu desde a última chamada, e as esquece.
func (f *pagedTypesense) sent() []pagedSearch {
	f.mu.Lock()
	defer f.mu.Unlock()
	requests := f.requests
	f.requests = nil
	return requests
}

type thresholdPage struct {
	Results    []searchV3Result `json:"results"`
	Pagination struct {
		Page       int `json:"page"`
		PerPage    int `json:"per_page"`
		Total      int `json:"total"`
		TotalPages int `json:"total_pages"`
	} `json:"pagination"`
}

// do faz a busca numa rota nova (o cache de busca é por Engine) e devolve o status e o corpo.
func (f *pagedTypesense) do(t *testing.T, query string) (int, []byte) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	client := typesense.NewClient(typesense.WithServer(f.server.URL), typesense.WithAPIKey("test-key"))
	collections := map[string]*v3.CollectionConfig{}
	for name := range f.hits {
		collections[name] = v3.DefaultPrefRioConfig()
	}
	engine := search.NewEngine(
		adapter.NewTypesenseAdapter(client, f.server.URL, "test-key"),
		nil,
		nil,
		nil,
		collections,
		"prefrio_services_base",
	)
	r := gin.New()
	r.GET("/api/v3/search", NewSearchHandlerV3(engine).Search)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v3/search?"+query, nil))
	return w.Code, w.Body.Bytes()
}

func (f *pagedTypesense) get(t *testing.T, query string) thresholdPage {
	t.Helper()
	status, body := f.do(t, query)
	if status != http.StatusOK {
		t.Fatalf("%s: status %d, esperado 200; corpo: %s", query, status, body)
	}
	var page thresholdPage
	if err := json.Unmarshal(body, &page); err != nil {
		t.Fatalf("%s: corpo não é JSON: %v; corpo: %s", query, err, body)
	}
	if page.Results == nil {
		t.Fatalf("%s: results veio nulo, esperado lista (vazia, se for o caso); corpo: %s", query, body)
	}
	return page
}

// pages percorre todas as páginas da busca, da 1 até total_pages, e devolve cada uma.
func (f *pagedTypesense) pages(t *testing.T, query string, perPage int) []thresholdPage {
	t.Helper()
	first := f.get(t, fmt.Sprintf("%s&per_page=%d&page=1", query, perPage))
	pages := []thresholdPage{first}
	for page := 2; page <= first.Pagination.TotalPages; page++ {
		pages = append(pages, f.get(t, fmt.Sprintf("%s&per_page=%d&page=%d", query, perPage, page)))
	}
	return pages
}

func flatten(pages []thresholdPage) []searchV3Result {
	var all []searchV3Result
	for _, p := range pages {
		all = append(all, p.Results...)
	}
	return all
}

// hitsByRelevance monta n hits de uma collection em ordem decrescente de text_match: os
// primeiros sem typo e com a posição do termo cada vez pior, os últimos com um typo.
func hitsByRelevance(prefix string, exact, typo int) []scoreTextHit {
	var hits []scoreTextHit
	for i := 0; i < exact; i++ {
		hits = append(hits, scoreTextHit{id: fmt.Sprintf("%s-exato-%02d", prefix, i), category: "Tributos", textMatch: scoreTextMatch(0, int64(i*10))})
	}
	for i := 0; i < typo; i++ {
		hits = append(hits, scoreTextHit{id: fmt.Sprintf("%s-typo-%02d", prefix, i), category: "Tributos", textMatch: scoreTextMatch(1, int64(i*10))})
	}
	return hits
}

// manyHits monta n hits que passam em qualquer threshold razoável: o text_match desce de um em um.
func manyHits(prefix string, n int) []scoreTextHit {
	base := scoreTextMatch(0, 0)
	hits := make([]scoreTextHit, n)
	for i := range hits {
		hits[i] = scoreTextHit{id: fmt.Sprintf("%s-%04d", prefix, i), category: "Tributos", textMatch: base - int64(i)}
	}
	return hits
}

const thresholdQuery = "q=certidao&type=keyword&expand=false&recency=false"

// DEV-1134: com um threshold que remove resultados, o total e as páginas descrevem o conjunto
// filtrado: a soma dos resultados das páginas é o pagination.total, cada página (menos a última)
// vem cheia e o conjunto é o mesmo que o da busca sem paginar, filtrado pelo threshold. Antes, o
// filtro só alcançava a página que o Typesense devolveu e o total era o dele, antes do filtro.
func TestSearchV3_ThresholdPaginaDepoisDoFiltro(t *testing.T) {
	f := newPagedTypesense(t, map[string][]scoreTextHit{"prefrio_services_base": hitsByRelevance("a", 8, 6)})

	everything := f.get(t, thresholdQuery+"&per_page=100")
	const threshold = 0.6
	var want []string
	for _, r := range everything.Results {
		if r.Score.Text >= threshold {
			want = append(want, r.ID)
		}
	}
	if len(want) <= 6 || len(want) >= len(everything.Results) {
		t.Fatalf("premissa do teste: o threshold deveria manter mais de 6 e remover alguns dos %d resultados, manteve %d", len(everything.Results), len(want))
	}

	const perPage = 3
	pages := f.pages(t, fmt.Sprintf("%s&threshold=%v", thresholdQuery, threshold), perPage)

	got := flatten(pages)
	if strings.Join(resultIDs(got), ",") != strings.Join(want, ",") {
		t.Errorf("resultados das páginas = %v, esperado os de score.text >= %v, na ordem: %v", resultIDs(got), threshold, want)
	}
	for _, r := range got {
		if r.Score.Text < threshold {
			t.Errorf("%s ficou com score.text %v, abaixo do threshold %v", r.ID, r.Score.Text, threshold)
		}
	}
	wantPages := (len(want) + perPage - 1) / perPage
	for i, p := range pages {
		if p.Pagination.Total != len(want) {
			t.Errorf("página %d: pagination.total = %d, esperado %d (a soma das páginas)", i+1, p.Pagination.Total, len(want))
		}
		if p.Pagination.TotalPages != wantPages || len(pages) != wantPages {
			t.Errorf("página %d: total_pages = %d e %d páginas percorridas, esperado %d", i+1, p.Pagination.TotalPages, len(pages), wantPages)
		}
		if p.Pagination.Page != i+1 || p.Pagination.PerPage != perPage {
			t.Errorf("página %d: page = %d e per_page = %d", i+1, p.Pagination.Page, p.Pagination.PerPage)
		}
		if i < len(pages)-1 && len(p.Results) != perPage {
			t.Errorf("página %d veio com %d resultados, esperado a página cheia (%d)", i+1, len(p.Results), perPage)
		}
	}
	if last := pages[len(pages)-1]; len(last.Results) == 0 || len(last.Results) > perPage {
		t.Errorf("a última página veio com %d resultados, esperado de 1 a %d", len(last.Results), perPage)
	}
	if len(got) != len(want) {
		t.Errorf("a soma das páginas é %d resultados, e o total é %d", len(got), len(want))
	}
}

// DEV-1134: a página além da última do conjunto filtrado vem vazia (lista, não nula), com o
// mesmo total.
func TestSearchV3_ThresholdPaginaAlemDoFim(t *testing.T) {
	f := newPagedTypesense(t, map[string][]scoreTextHit{"prefrio_services_base": hitsByRelevance("a", 8, 6)})

	pages := f.pages(t, thresholdQuery+"&threshold=0.6", 3)
	total := pages[0].Pagination.Total

	for _, page := range []int{len(pages) + 1, len(pages) + 50, 1 << 60} {
		beyond := f.get(t, fmt.Sprintf("%s&threshold=0.6&per_page=3&page=%d", thresholdQuery, page))
		if len(beyond.Results) != 0 {
			t.Errorf("página %d: %d resultados, esperado nenhum", page, len(beyond.Results))
		}
		if beyond.Pagination.Total != total || beyond.Pagination.TotalPages != len(pages) {
			t.Errorf("página %d: total %d e %d páginas, esperado %d e %d", page, beyond.Pagination.Total, beyond.Pagination.TotalPages, total, len(pages))
		}
	}
}

// DEV-1134: busca sem resultado com threshold responde total 0, sem páginas e lista vazia.
func TestSearchV3_ThresholdSemResultados(t *testing.T) {
	f := newPagedTypesense(t, map[string][]scoreTextHit{"prefrio_services_base": nil})

	body := f.get(t, thresholdQuery+"&threshold=0.5")
	if len(body.Results) != 0 || body.Pagination.Total != 0 || body.Pagination.TotalPages != 0 {
		t.Errorf("resposta = %+v com %d resultados, esperado total 0, 0 páginas e lista vazia", body.Pagination, len(body.Results))
	}
}

// DEV-1134: com várias collections, a página sai do conjunto filtrado e ordenado de todas elas,
// não da página de cada uma.
func TestSearchV3_ThresholdPaginaVariasCollections(t *testing.T) {
	f := newPagedTypesense(t, map[string][]scoreTextHit{
		"colecao-a": hitsByRelevance("a", 5, 3),
		"colecao-b": hitsByRelevance("b", 4, 4),
	})
	query := thresholdQuery + "&collections=colecao-a,colecao-b"

	everything := f.get(t, query+"&per_page=100")
	var want []string
	for _, r := range everything.Results {
		if r.Score.Text >= 0.6 {
			want = append(want, r.ID)
		}
	}
	if len(want) < 6 || len(want) >= len(everything.Results) {
		t.Fatalf("premissa do teste: o threshold deveria remover alguns dos %d resultados e manter pelo menos 6, manteve %d", len(everything.Results), len(want))
	}

	const perPage = 4
	pages := f.pages(t, query+"&threshold=0.6", perPage)

	if got := resultIDs(flatten(pages)); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("resultados das páginas = %v, esperado %v", got, want)
	}
	for i, p := range pages {
		if p.Pagination.Total != len(want) {
			t.Errorf("página %d: pagination.total = %d, esperado %d", i+1, p.Pagination.Total, len(want))
		}
		if len(p.Results) > perPage {
			t.Errorf("página %d veio com %d resultados, mais que o per_page %d", i+1, len(p.Results), perPage)
		}
	}
}

// DEV-1134: o conjunto filtrado vem de todos os hits do Typesense, lidos em páginas dentro do
// limite de hits por página dele; quando tudo cabe na primeira, não há leitura a mais.
func TestSearchV3_ThresholdLeTodosOsCandidatos(t *testing.T) {
	t.Run("cabe numa página do Typesense: uma leitura", func(t *testing.T) {
		f := newPagedTypesense(t, map[string][]scoreTextHit{"prefrio_services_base": hitsByRelevance("a", 8, 6)})

		f.get(t, thresholdQuery+"&threshold=0.6&per_page=3&page=2")

		sent := f.sent()
		if len(sent) != 1 || sent[0].page != 1 || sent[0].perPage != typesenseMaxPerPage {
			t.Errorf("buscas ao Typesense = %+v, esperado uma, da página 1 com per_page %d", sent, typesenseMaxPerPage)
		}
	})

	t.Run("passa de uma página do Typesense: lê as seguintes sem repetir resultado", func(t *testing.T) {
		const total = 600
		f := newPagedTypesense(t, map[string][]scoreTextHit{"prefrio_services_base": manyHits("a", total)})

		pages := f.pages(t, thresholdQuery+"&threshold=0.5", 100)

		if len(pages) != total/100 {
			t.Fatalf("%d páginas, esperado %d", len(pages), total/100)
		}
		seen := map[string]bool{}
		for i, p := range pages {
			if p.Pagination.Total != total || len(p.Results) != 100 {
				t.Errorf("página %d: total %d e %d resultados, esperado %d e 100", i+1, p.Pagination.Total, len(p.Results), total)
			}
			for _, r := range p.Results {
				if seen[r.ID] {
					t.Errorf("%s apareceu em mais de uma página", r.ID)
				}
				seen[r.ID] = true
			}
		}
		if len(seen) != total {
			t.Errorf("%d resultados distintos nas páginas, esperado %d", len(seen), total)
		}
		for _, s := range f.sent() {
			if s.perPage > typesenseMaxPerPage {
				t.Errorf("busca com per_page %d, acima do máximo do Typesense (%d)", s.perPage, typesenseMaxPerPage)
			}
		}
	})

	t.Run("a leitura pagina até o teto de hits por collection", func(t *testing.T) {
		f := newPagedTypesense(t, map[string][]scoreTextHit{"prefrio_services_base": manyHits("a", 1200)})

		body := f.get(t, thresholdQuery+"&threshold=0.5&per_page=100")

		if body.Pagination.Total != 1000 || body.Pagination.TotalPages != 10 || len(body.Results) != 100 {
			t.Errorf("paginação = %+v com %d resultados, esperado total 1000 (o teto), 10 páginas e 100 resultados", body.Pagination, len(body.Results))
		}
		var pagesRead []int
		for _, s := range f.sent() {
			pagesRead = append(pagesRead, s.page)
		}
		if fmt.Sprint(pagesRead) != "[1 2 3 4]" {
			t.Errorf("páginas lidas do Typesense = %v, esperado [1 2 3 4]", pagesRead)
		}
	})

	t.Run("found acima do que as páginas devolvem: para na página sem hit novo", func(t *testing.T) {
		f := newPagedTypesense(t, map[string][]scoreTextHit{"prefrio_services_base": hitsByRelevance("a", 8, 6)})
		f.found = map[string]int{"prefrio_services_base": 900}

		body := f.get(t, thresholdQuery+"&threshold=0.6&per_page=3")

		if body.Pagination.Total != 8 {
			t.Errorf("pagination.total = %d, esperado 8 (os que passam entre os 14 hits que existem)", body.Pagination.Total)
		}
		var pagesRead []int
		for _, s := range f.sent() {
			pagesRead = append(pagesRead, s.page)
		}
		if fmt.Sprint(pagesRead) != "[1 2]" {
			t.Errorf("páginas lidas do Typesense = %v, esperado [1 2]: a segunda veio sem hit novo", pagesRead)
		}
	})

	t.Run("sem threshold a paginação é a do Typesense", func(t *testing.T) {
		f := newPagedTypesense(t, map[string][]scoreTextHit{"prefrio_services_base": hitsByRelevance("a", 8, 6)})

		body := f.get(t, thresholdQuery+"&per_page=3&page=2")

		if body.Pagination.Total != 14 || body.Pagination.TotalPages != 5 || len(body.Results) != 3 {
			t.Errorf("paginação = %+v com %d resultados, esperado total 14, 5 páginas e 3 resultados", body.Pagination, len(body.Results))
		}
		sent := f.sent()
		if len(sent) != 1 || sent[0].page != 2 || sent[0].perPage != 3 {
			t.Errorf("buscas ao Typesense = %+v, esperado uma, da página 2 com per_page 3", sent)
		}
	})
}

// DEV-1134: com a expansão por sinônimos, as buscas alternativas também são lidas até o fim, e
// um serviço que a principal e a alternativa acham aparece uma vez só.
func TestSearchV3_ThresholdComExpansaoNaoRepeteResultado(t *testing.T) {
	const total = 300
	f := newPagedTypesense(t, map[string][]scoreTextHit{"prefrio_services_base": manyHits("a", total)})

	pages := f.pages(t, "q=iptu&type=keyword&expand=true&recency=false&threshold=0.5", 100)

	var queries = map[string]bool{}
	for _, s := range f.sent() {
		queries[s.q] = true
	}
	if len(queries) < 2 {
		t.Fatalf("premissa do teste: a busca deveria levar uma alternativa por sinônimo, buscas: %v", queries)
	}
	seen := map[string]bool{}
	for _, r := range flatten(pages) {
		if seen[r.ID] {
			t.Errorf("%s apareceu mais de uma vez", r.ID)
		}
		seen[r.ID] = true
	}
	if len(seen) != total || pages[0].Pagination.Total != total {
		t.Errorf("%d resultados distintos e total %d, esperado %d", len(seen), pages[0].Pagination.Total, total)
	}
}

// DEV-1134: em mode=agent o total da resposta também é o do conjunto filtrado.
func TestSearchV3_ThresholdTotalNoModoAgent(t *testing.T) {
	f := newPagedTypesense(t, map[string][]scoreTextHit{"prefrio_services_base": hitsByRelevance("a", 8, 6)})

	want := f.get(t, thresholdQuery+"&threshold=0.6&per_page=3").Pagination.Total

	status, raw := f.do(t, thresholdQuery+"&threshold=0.6&per_page=3&mode=agent")
	if status != http.StatusOK {
		t.Fatalf("status %d, esperado 200; corpo: %s", status, raw)
	}
	var agent struct {
		Total   int               `json:"total"`
		Results []json.RawMessage `json:"results"`
	}
	if err := json.Unmarshal(raw, &agent); err != nil {
		t.Fatalf("corpo não é JSON: %v; corpo: %s", err, raw)
	}
	if agent.Total != want || len(agent.Results) != 3 {
		t.Errorf("total %d e %d resultados, esperado %d e 3", agent.Total, len(agent.Results), want)
	}
}

// DEV-1134: threshold fora de 0 a 1 não vira resposta incoerente (total 2 com lista vazia, no
// relato): é 400 que identifica o parâmetro, e o Typesense nem é consultado. Os limites do
// intervalo valem.
func TestSearchV3_ThresholdForaDoIntervaloResponde400(t *testing.T) {
	f := newPagedTypesense(t, map[string][]scoreTextHit{"prefrio_services_base": hitsByRelevance("a", 8, 6)})

	for _, threshold := range []string{"2", "1.0001", "-0.1", "-1", "1e9", "NaN", "Inf", "-Inf"} {
		status, body := f.do(t, thresholdQuery+"&per_page=98&threshold="+threshold)

		if status != http.StatusBadRequest {
			t.Errorf("threshold=%s: status %d, esperado 400; corpo: %s", threshold, status, body)
			continue
		}
		var errBody struct {
			Error string `json:"error"`
		}
		if err := json.Unmarshal(body, &errBody); err != nil || !strings.Contains(errBody.Error, "threshold") || !strings.Contains(errBody.Error, "0 a 1") {
			t.Errorf("threshold=%s: corpo %s, esperado erro que cita o threshold e o intervalo de 0 a 1", threshold, body)
		}
		if sent := f.sent(); len(sent) != 0 {
			t.Errorf("threshold=%s: o Typesense recebeu %d buscas, esperado nenhuma", threshold, len(sent))
		}
	}

	for _, threshold := range []string{"0", "0.5", "1", "1.0", ""} {
		if status, body := f.do(t, thresholdQuery+"&threshold="+threshold); status != http.StatusOK {
			t.Errorf("threshold=%q: status %d, esperado 200; corpo: %s", threshold, status, body)
		}
	}
}
