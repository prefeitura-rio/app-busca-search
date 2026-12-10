package handlers

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
	v3 "github.com/prefeitura-rio/app-busca-search/internal/models/v3"
	"github.com/prefeitura-rio/app-busca-search/internal/search"
	"github.com/prefeitura-rio/app-busca-search/internal/search/adapter"
	"github.com/typesense/typesense-go/v3/typesense"
)

// cacheFakeTypesense responde ao /multi_search como um Typesense cujo total de
// resultados depende do filtro recebido: cada combinação de filtros tem um total
// próprio, para que a resposta de uma busca denuncie quando vem do cache de outra.
type cacheFakeTypesense struct {
	mu      sync.Mutex
	filters []string
	typos   []interface{} // num_typos de cada busca recebida (nil quando ausente)
	server  *httptest.Server
}

// totalPorFiltro: total que o Typesense falso devolve para cada filter_by (a busca
// pública sempre manda status:=1).
var totalPorFiltro = map[string]int{
	"status:=1":                                                9,
	"status:=1 && orgao_gestor:=`1400`":                        1,
	"status:=1 && sub_categoria:=`certidoes`":                  2,
	"status:=1 && is_free:=true":                               4,
	"status:=1 && is_free:=false":                              5,
	"status:=1 && tema_geral:=`documentos`":                    8,
	"status:=1 && orgao_gestor:=`1400` && is_free:=true":       10,
	"status:=1 && orgao_gestor:=`1400` && is_free:=false":      11,
	"status:=1 && sub_categoria:=`certidoes` && is_free:=true": 12,
}

func newCacheFakeTypesense(t *testing.T) *cacheFakeTypesense {
	t.Helper()
	f := &cacheFakeTypesense{}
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
		// DEV-1132: a expansão por sinônimos manda, no mesmo lote, uma busca alternativa por
		// sinônimo (com outra q) além da busca da query do cidadão em cada collection. Estes
		// testes contam as buscas da query do cidadão, que são as que o cache e os parâmetros
		// da rota decidem; as alternativas respondem como o lote pede, mas não são contadas.
		var citizenQuery interface{}
		if len(body.Searches) > 0 {
			citizenQuery = body.Searches[0]["q"]
		}
		results := make([]string, 0, len(body.Searches))
		for _, s := range body.Searches {
			filterBy, _ := s["filter_by"].(string)
			if s["q"] == citizenQuery {
				f.record(filterBy)
				f.recordTypos(s["num_typos"])
			}
			results = append(results, fmt.Sprintf(`{"found":%d,"hits":[]}`, f.totalFor(filterBy)))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"results":[%s]}`, strings.Join(results, ","))
	}))
	t.Cleanup(f.server.Close)
	return f
}

// totalFor ignora a ordem das cláusulas (o adapter monta o filter_by a partir de um
// map) e procura o total pela combinação de cláusulas.
func (f *cacheFakeTypesense) totalFor(filterBy string) int {
	for want, total := range totalPorFiltro {
		if sameClauses(want, filterBy) {
			return total
		}
	}
	return -1
}

func sameClauses(a, b string) bool {
	as, bs := strings.Split(a, " && "), strings.Split(b, " && ")
	if len(as) != len(bs) {
		return false
	}
	set := make(map[string]bool, len(as))
	for _, c := range as {
		set[c] = true
	}
	for _, c := range bs {
		if !set[c] {
			return false
		}
	}
	return true
}

func (f *cacheFakeTypesense) record(filterBy string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.filters = append(f.filters, filterBy)
}

func (f *cacheFakeTypesense) recordTypos(numTypos interface{}) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.typos = append(f.typos, numTypos)
}

func (f *cacheFakeTypesense) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.filters)
}

// cacheSearchRouter monta a rota GET /api/v3/search como em routes.go, com um motor
// novo (e portanto um cache vazio) apontando para o Typesense falso.
func cacheSearchRouter(f *cacheFakeTypesense) *gin.Engine {
	gin.SetMode(gin.TestMode)
	client := typesense.NewClient(typesense.WithServer(f.server.URL), typesense.WithAPIKey("test-key"))
	engine := search.NewEngine(
		adapter.NewTypesenseAdapter(client, f.server.URL, "test-key"),
		nil, // sem Gemini: type=hybrid cai para keyword
		nil,
		nil,
		map[string]*v3.CollectionConfig{"prefrio_services_base": v3.DefaultPrefRioConfig()},
		"prefrio_services_base",
	)
	r := gin.New()
	r.GET("/api/v3/search", NewSearchHandlerV3(engine).Search)
	return r
}

// searchTotal faz a busca e devolve pagination.total e timing.total_ms.
func searchTotal(t *testing.T, r *gin.Engine, query string) (total int, totalMs float64) {
	t.Helper()
	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v3/search?"+query, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET /api/v3/search?%s: status %d, corpo %s", query, w.Code, w.Body.String())
	}
	var resp struct {
		Pagination struct {
			Total int `json:"total"`
		} `json:"pagination"`
		Timing struct {
			TotalMs float64 `json:"total_ms"`
		} `json:"timing"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("resposta inválida: %v (%s)", err, w.Body.String())
	}
	return resp.Pagination.Total, resp.Timing.TotalMs
}

func baseQuery(extra string, perPage int) string {
	q := url.Values{}
	q.Set("q", "certidão")
	q.Set("type", "keyword")
	q.Set("per_page", fmt.Sprint(perPage))
	s := q.Encode()
	if extra != "" {
		s += "&" + extra
	}
	return s
}

// DEV-1054: a sequência da issue. A e B diferem só no orgao (e C e D, em ordem
// inversa, com outro per_page): cada uma recebe o total da própria combinação de
// filtros, nunca o da outra guardado no cache.
func TestSearchV3_CacheNaoMisturaBuscaComEDemFiltroDeOrgao(t *testing.T) {
	f := newCacheFakeTypesense(t)
	r := cacheSearchRouter(f)

	steps := []struct {
		name  string
		query string
		want  int
	}{
		{"A: orgao=1400, per_page=21", baseQuery("orgao=1400", 21), 1},
		{"B: sem filtro, per_page=21", baseQuery("", 21), 9},
		{"C: sem filtro, per_page=22", baseQuery("", 22), 9},
		{"D: orgao=1400, per_page=22", baseQuery("orgao=1400", 22), 1},
	}
	for _, s := range steps {
		got, _ := searchTotal(t, r, s.query)
		if got != s.want {
			t.Errorf("%s: pagination.total = %d, esperado %d", s.name, got, s.want)
		}
	}
	if got := f.calls(); got != len(steps) {
		t.Errorf("%d buscas no Typesense, esperado %d (nenhuma das quatro compartilha entrada de cache)", got, len(steps))
	}
}

// Cada filtro, sozinho e no mesmo per_page, não recebe a resposta guardada da busca
// sem filtro nem a de outro filtro, e a repetição de cada busca sai do cache.
func TestSearchV3_CacheSeparaCadaFiltro(t *testing.T) {
	f := newCacheFakeTypesense(t)
	r := cacheSearchRouter(f)

	searches := []struct {
		name  string
		extra string
		want  int
	}{
		{"sem filtro", "", 9},
		{"orgao", "orgao=1400", 1},
		{"sub_category", "sub_category=certidoes", 2},
		{"is_free=true", "is_free=true", 4},
		{"is_free=false", "is_free=false", 5},
		{"category", "category=documentos", 8},
		{"orgao e is_free=true", "orgao=1400&is_free=true", 10},
		{"orgao e is_free=false", "orgao=1400&is_free=false", 11},
		{"sub_category e is_free=true", "sub_category=certidoes&is_free=true", 12},
	}

	// 1ª passada: cada busca vai ao Typesense e devolve o total da própria combinação.
	for _, s := range searches {
		got, _ := searchTotal(t, r, baseQuery(s.extra, 21))
		if got != s.want {
			t.Errorf("%s: pagination.total = %d, esperado %d", s.name, got, s.want)
		}
	}
	if got := f.calls(); got != len(searches) {
		t.Fatalf("1ª passada: %d buscas no Typesense, esperado %d", got, len(searches))
	}

	// 2ª passada, em ordem inversa: tudo sai do cache, com o total certo de cada uma.
	for i := len(searches) - 1; i >= 0; i-- {
		s := searches[i]
		got, _ := searchTotal(t, r, baseQuery(s.extra, 21))
		if got != s.want {
			t.Errorf("%s (repetida): pagination.total = %d, esperado %d", s.name, got, s.want)
		}
	}
	if got := f.calls(); got != len(searches) {
		t.Errorf("2ª passada: %d buscas no Typesense, esperado %d (a repetição deve vir do cache)", got, len(searches))
	}
}

// A mesma busca repetida sem mudança continua vindo do cache (mesmo timing.total_ms
// e nenhuma nova chamada ao Typesense), inclusive quando informa expand, recency e
// typos, que antes entravam na chave pelo endereço do ponteiro e nunca acertavam.
func TestSearchV3_RepeticaoVemDoCache(t *testing.T) {
	tests := []struct {
		name  string
		extra string
	}{
		{"sem parâmetros opcionais", ""},
		{"com filtro", "orgao=1400"},
		{"com expand, recency e typos", "expand=false&recency=false&typos=1"},
		{"com expand, recency e typos e filtro", "expand=true&recency=true&typos=2&orgao=1400&is_free=true"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newCacheFakeTypesense(t)
			r := cacheSearchRouter(f)

			query := baseQuery(tt.extra, 21)
			total1, ms1 := searchTotal(t, r, query)
			total2, ms2 := searchTotal(t, r, query)

			if f.calls() != 1 {
				t.Errorf("%d buscas no Typesense para a mesma busca repetida, esperado 1 (a 2ª vem do cache)", f.calls())
			}
			if total1 != total2 || ms1 != ms2 {
				t.Errorf("a repetição não devolveu a resposta guardada: total %d/%d, total_ms %v/%v", total1, total2, ms1, ms2)
			}
		})
	}
}

// Informar o que já é o padrão do modo reaproveita a entrada de cache da busca sem o
// parâmetro (o padrão do modo human é expand=true, recency=true e typos=2).
func TestSearchV3_ParametroNoPadraoDoModoReaproveitaOCache(t *testing.T) {
	f := newCacheFakeTypesense(t)
	r := cacheSearchRouter(f)

	searchTotal(t, r, baseQuery("", 21))
	searchTotal(t, r, baseQuery("expand=true&recency=true&typos=2", 21))
	if f.calls() != 1 {
		t.Errorf("%d buscas no Typesense, esperado 1: informar o padrão do modo não muda o resultado", f.calls())
	}

	// O oposto do padrão muda o resultado: busca nova.
	searchTotal(t, r, baseQuery("expand=false", 21))
	if f.calls() != 2 {
		t.Errorf("%d buscas no Typesense, esperado 2: expand=false não é o padrão do modo human", f.calls())
	}
}
