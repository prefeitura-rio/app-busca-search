package handlers

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
	v3 "github.com/prefeitura-rio/app-busca-search/internal/models/v3"
	"github.com/prefeitura-rio/app-busca-search/internal/search"
	"github.com/prefeitura-rio/app-busca-search/internal/search/adapter"
	"github.com/typesense/typesense-go/v3/typesense"
)

// filterSchemaTypesense responde ao /multi_search como o Typesense de verdade com os
// filtros da coleção de serviços: avalia status, is_free, sub_categoria, tema_geral e
// orgao_gestor sobre os serviços em memória e, para um campo que não existe no schema,
// devolve HTTP 200 com {"code":400,"error":...} no resultado daquela busca (como o
// multi_search do Typesense faz), em vez de uma lista vazia.
type filterSchemaTypesense struct {
	mu      sync.Mutex
	filters []string
	docs    []map[string]interface{}
	// withSubcategoria diz se a coleção já tem o campo sub_categoria (schema v3 aplicado).
	withSubcategoria bool
	// status, quando diferente de zero, faz o Typesense responder a esse HTTP no lugar do resultado.
	status int
	// searchError, quando preenchido, faz cada busca do multi_search falhar com esse erro (code 400).
	searchError string
	// absentCollections são collections configuradas na busca mas inexistentes no Typesense:
	// a busca delas volta com {"code":404,"error":"Not found."}, como o multi_search faz.
	absentCollections []string
	server            *httptest.Server
}

func filterSchemaServices() []map[string]interface{} {
	service := func(id string, status int, isFree bool, tema, sub, orgao string) map[string]interface{} {
		return map[string]interface{}{
			"id":            id,
			"nome_servico":  "Serviço " + id,
			"status":        status,
			"is_free":       isFree,
			"tema_geral":    tema,
			"sub_categoria": sub,
			"orgao_gestor":  []string{orgao},
		}
	}
	return []map[string]interface{}{
		service("a", 1, true, "Tributos", "IPTU", "1400"),
		service("b", 1, true, "Tributos", "ISS", "1400"),
		service("c", 1, true, "Educação", "Matrícula", "2000"),
		service("d", 1, false, "Tributos", "IPTU", "1400"),
		service("e", 1, false, "Educação", "Matrícula", "2000"),
		service("rascunho", 0, true, "Tributos", "IPTU", "1400"),
	}
}

func newFilterSchemaTypesense(t *testing.T, withSubcategoria bool) *filterSchemaTypesense {
	t.Helper()
	f := &filterSchemaTypesense{docs: filterSchemaServices(), withSubcategoria: withSubcategoria}
	f.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/multi_search" {
			http.Error(w, "rota inesperada: "+r.Method+" "+r.URL.Path, http.StatusNotFound)
			return
		}
		if f.status != 0 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(f.status)
			_, _ = w.Write([]byte(`{"message":"Not Ready or Lagging: segredo-do-typesense"}`))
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
			filterBy, _ := s["filter_by"].(string)
			f.record(filterBy)
			if collection, _ := s["collection"].(string); f.isAbsent(collection) {
				results = append(results, `{"code":404,"error":"Not found."}`)
				continue
			}
			results = append(results, f.evaluate(filterBy))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"results":[%s]}`, strings.Join(results, ","))
	}))
	t.Cleanup(f.server.Close)
	return f
}

func (f *filterSchemaTypesense) isAbsent(collection string) bool {
	for _, absent := range f.absentCollections {
		if absent == collection {
			return true
		}
	}
	return false
}

func (f *filterSchemaTypesense) record(filterBy string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.filters = append(f.filters, filterBy)
}

// recorded devolve as cláusulas (ordenadas) de cada filter_by recebido.
func (f *filterSchemaTypesense) recorded() [][]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([][]string, 0, len(f.filters))
	for _, filterBy := range f.filters {
		clauses := strings.Split(filterBy, " && ")
		sort.Strings(clauses)
		out = append(out, clauses)
	}
	return out
}

func (f *filterSchemaTypesense) evaluate(filterBy string) string {
	if f.searchError != "" {
		return fmt.Sprintf(`{"code":400,"error":%q}`, f.searchError)
	}
	known := map[string]bool{"status": true, "is_free": true, "tema_geral": true, "orgao_gestor": true, "sub_categoria": f.withSubcategoria}
	type clause struct{ field, value string }
	var clauses []clause
	for _, raw := range strings.Split(filterBy, " && ") {
		field, value, ok := strings.Cut(raw, ":=")
		if !ok {
			continue
		}
		if !known[field] {
			return fmt.Sprintf("{\"code\":400,\"error\":\"Could not find a filter field named `%s` in the schema.\"}", field)
		}
		clauses = append(clauses, clause{field, strings.Trim(value, "`")})
	}

	hits := make([]string, 0)
	for _, doc := range f.docs {
		match := true
		for _, c := range clauses {
			var got string
			switch v := doc[c.field].(type) {
			case []string:
				got = strings.Join(v, ",")
			default:
				got = fmt.Sprint(v)
			}
			if got != c.value {
				match = false
				break
			}
		}
		if match {
			encoded, _ := json.Marshal(doc)
			hits = append(hits, fmt.Sprintf(`{"document":%s,"text_match":578730123365187705}`, encoded))
		}
	}
	return fmt.Sprintf(`{"found":%d,"hits":[%s]}`, len(hits), strings.Join(hits, ","))
}

// filterSchemaRouter monta GET /api/v3/search sobre um Engine novo (o cache de busca é por
// Engine, então cada busca destes testes parte sem cache).
func filterSchemaRouter(f *filterSchemaTypesense) *gin.Engine {
	gin.SetMode(gin.TestMode)
	client := typesense.NewClient(typesense.WithServer(f.server.URL), typesense.WithAPIKey("test-key"))
	collections := map[string]*v3.CollectionConfig{"prefrio_services_base": v3.DefaultPrefRioConfig()}
	for _, absent := range f.absentCollections {
		collections[absent] = v3.DefaultPrefRioConfig()
	}
	engine := search.NewEngine(
		adapter.NewTypesenseAdapter(client, f.server.URL, "test-key"),
		nil, // sem Gemini: a busca usa só o texto
		nil,
		nil,
		collections,
		"prefrio_services_base",
	)
	r := gin.New()
	r.GET("/api/v3/search", NewSearchHandlerV3(engine).Search)
	return r
}

func getSearchV3(t *testing.T, f *filterSchemaTypesense, extraQuery string) *httptest.ResponseRecorder {
	t.Helper()
	path := "/api/v3/search?q=certidao&type=keyword&expand=false"
	if extraQuery != "" {
		path += "&" + extraQuery
	}
	w := httptest.NewRecorder()
	filterSchemaRouter(f).ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
	return w
}

func searchV3Total(t *testing.T, w *httptest.ResponseRecorder) int {
	t.Helper()
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, esperado 200; corpo: %s", w.Code, w.Body.String())
	}
	var body struct {
		Pagination struct {
			Total int `json:"total"`
		} `json:"pagination"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("corpo não é JSON: %v; corpo: %s", err, w.Body.String())
	}
	return body.Pagination.Total
}

// DEV-1055: is_free e sub_category filtram os campos que existem no schema (is_free e
// sub_categoria), e status:=1 continua em toda busca.
func TestSearchV3Filters_UsamOsCamposDoSchema(t *testing.T) {
	tests := []struct {
		name  string
		query string
		want  []string
	}{
		{"sem filtro", "", []string{"status:=1"}},
		{"is_free=true", "is_free=true", []string{"is_free:=true", "status:=1"}},
		{"is_free=false", "is_free=false", []string{"is_free:=false", "status:=1"}},
		{"sub_category", "sub_category=IPTU", []string{"status:=1", "sub_categoria:=`IPTU`"}},
		{
			"is_free, sub_category, category e orgao juntos",
			"is_free=false&sub_category=IPTU&category=Tributos&orgao=1400",
			[]string{"is_free:=false", "orgao_gestor:=`1400`", "status:=1", "sub_categoria:=`IPTU`", "tema_geral:=`Tributos`"},
		},
		{"status do cliente não vence o filtro de publicados", "status=0&is_free=true", []string{"is_free:=true", "status:=1"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFilterSchemaTypesense(t, true)
			w := getSearchV3(t, f, tt.query)
			if w.Code != http.StatusOK {
				t.Fatalf("status %d, esperado 200; corpo: %s", w.Code, w.Body.String())
			}
			got := f.recorded()
			if len(got) != 1 {
				t.Fatalf("%d buscas no Typesense, esperado 1: %v", len(got), got)
			}
			if strings.Join(got[0], " && ") != strings.Join(tt.want, " && ") {
				t.Errorf("filter_by = %v, esperado %v", got[0], tt.want)
			}
		})
	}
}

// DEV-1055: is_free=true e is_free=false somam o total da busca sem filtro, e os
// rascunhos ficam fora de todos.
func TestSearchV3Filters_IsFreeSomaOTotalSemFiltro(t *testing.T) {
	f := newFilterSchemaTypesense(t, true)

	all := searchV3Total(t, getSearchV3(t, f, ""))
	free := searchV3Total(t, getSearchV3(t, f, "is_free=true"))
	paid := searchV3Total(t, getSearchV3(t, f, "is_free=false"))

	if all != 5 || free != 3 || paid != 2 {
		t.Errorf("totais sem filtro=%d, is_free=true=%d, is_free=false=%d; esperado 5, 3 e 2", all, free, paid)
	}
	if free+paid != all {
		t.Errorf("is_free=true (%d) + is_free=false (%d) != total sem filtro (%d)", free, paid, all)
	}
}

// DEV-1055: sub_category restringe pelo serviço (sub_categoria), combina com category e
// uma subcategoria sem serviço publicado devolve lista vazia sem erro.
func TestSearchV3Filters_SubCategoryFiltraPorSubcategoria(t *testing.T) {
	tests := []struct {
		query string
		want  int
	}{
		{"sub_category=IPTU", 2},
		{"sub_category=ISS", 1},
		{"sub_category=IPTU&category=Educa%C3%A7%C3%A3o", 0},
		{"sub_category=Inexistente", 0},
	}
	for _, tt := range tests {
		t.Run(tt.query, func(t *testing.T) {
			f := newFilterSchemaTypesense(t, true)
			if got := searchV3Total(t, getSearchV3(t, f, tt.query)); got != tt.want {
				t.Errorf("pagination.total = %d, esperado %d", got, tt.want)
			}
		})
	}
}

// DEV-1055: tempo_max e digital não têm campo indexado: respondem 400 identificando o
// filtro, antes de qualquer busca no Typesense (nunca 200 com lista vazia).
func TestSearchV3Filters_SemCampoIndexadoRespondem400(t *testing.T) {
	tests := []struct {
		name  string
		query string
		names []string
	}{
		{"tempo_max", "tempo_max=imediato", []string{"tempo_max"}},
		{"tempo_max hostil", "tempo_max=" + url.QueryEscape("imediato` || status:=0"), []string{"tempo_max"}},
		{"digital=true", "digital=true", []string{"digital"}},
		{"digital=false", "digital=false", []string{"digital"}},
		{"os dois", "tempo_max=1_dia&digital=true", []string{"tempo_max", "digital"}},
		{"com filtro válido junto", "is_free=true&digital=true", []string{"digital"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFilterSchemaTypesense(t, true)
			w := getSearchV3(t, f, tt.query)

			if w.Code != http.StatusBadRequest {
				t.Fatalf("status %d, esperado 400; corpo: %s", w.Code, w.Body.String())
			}
			var body map[string]string
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatalf("corpo não é JSON: %v; corpo: %s", err, w.Body.String())
			}
			for _, name := range tt.names {
				if !strings.Contains(body["error"], name) {
					t.Errorf("erro %q não identifica o filtro %q", body["error"], name)
				}
			}
			if got := f.recorded(); len(got) != 0 {
				t.Errorf("a busca com filtro não suportado chegou ao Typesense: %v", got)
			}
		})
	}
}

// captureLog desvia o log padrão para um buffer até o fim do teste.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	original := log.Writer()
	log.SetOutput(&logs)
	t.Cleanup(func() { log.SetOutput(original) })
	return &logs
}

// DEV-1055: erro de uma busca do multi_search (código no resultado, ou HTTP de erro do
// lote) responde 500 genérico, sem o corpo do Typesense, e vai ao log: nunca 200 vazio.
func TestSearchV3Filters_ErroDaBuscaNaoViraListaVazia(t *testing.T) {
	tests := []struct {
		name  string
		setup func(f *filterSchemaTypesense)
	}{
		{
			name: "erro no resultado da busca (campo de filtro inexistente)",
			setup: func(f *filterSchemaTypesense) {
				f.searchError = "Could not find a filter field named `is_free` in the schema."
			},
		},
		{
			name:  "Typesense indisponível",
			setup: func(f *filterSchemaTypesense) { f.status = http.StatusServiceUnavailable },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFilterSchemaTypesense(t, true)
			tt.setup(f)
			logs := captureLog(t)

			w := getSearchV3(t, f, "is_free=true")
			if w.Code != http.StatusInternalServerError {
				t.Fatalf("status %d, esperado 500; corpo: %s", w.Code, w.Body.String())
			}
			var body map[string]interface{}
			if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
				t.Fatalf("corpo não é JSON: %v; corpo: %s", err, w.Body.String())
			}
			if len(body) != 1 || body["error"] != "Erro ao executar busca" {
				t.Errorf("corpo = %s, esperado só {\"error\": \"Erro ao executar busca\"}", w.Body.String())
			}
			for _, leak := range []string{"Typesense", "Could not find", "is_free", "Not Ready", "segredo", "status 503", "127.0.0.1"} {
				if strings.Contains(w.Body.String(), leak) {
					t.Errorf("resposta vaza %q do erro interno: %s", leak, w.Body.String())
				}
			}
			if !strings.Contains(logs.String(), "erro ao executar busca v3") {
				t.Errorf("o erro da busca não foi ao log: %q", logs.String())
			}
		})
	}
}

// DEV-1055: com o schema v3 ainda não aplicado (coleção sem sub_categoria), sub_category
// responde lista vazia com log, como as rotas de subcategoria (DEV-850), e os demais
// filtros seguem funcionando.
func TestSearchV3Filters_SubCategoriaForaDoSchemaViraListaVazia(t *testing.T) {
	f := newFilterSchemaTypesense(t, false)

	logs := captureLog(t)

	if got := searchV3Total(t, getSearchV3(t, f, "sub_category=IPTU")); got != 0 {
		t.Errorf("sub_category sem o campo no schema: pagination.total = %d, esperado 0", got)
	}
	if !strings.Contains(logs.String(), "sub_categoria") {
		t.Errorf("a coleção sem sub_categoria não foi ao log: %q", logs.String())
	}

	if got := searchV3Total(t, getSearchV3(t, f, "is_free=true")); got != 3 {
		t.Errorf("is_free=true na coleção sem sub_categoria: pagination.total = %d, esperado 3", got)
	}
}

// DEV-1055 (regressão da 6.2): sem `collections`, a busca vai a todas as collections
// configuradas, e uma delas (go-cursos em staging) não existe no Typesense. A busca segue
// 200 com os serviços das demais, com ou sem filtro, e a ausência vai ao log.
func TestSearchV3Filters_CollectionConfiguradaSemExistirNoTypesense(t *testing.T) {
	tests := []struct {
		name  string
		query string
		want  int
	}{
		{"sem filtro", "", 5},
		{"is_free=true", "is_free=true", 3},
		{"is_free=false", "is_free=false", 2},
		{"category", "category=Tributos", 3},
		{"orgao", "orgao=1400", 3},
		{"sub_category", "sub_category=IPTU", 2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFilterSchemaTypesense(t, true)
			f.absentCollections = []string{"go-cursos"}
			logs := captureLog(t)

			if got := searchV3Total(t, getSearchV3(t, f, tt.query)); got != tt.want {
				t.Errorf("pagination.total = %d, esperado %d", got, tt.want)
			}
			if !strings.Contains(logs.String(), "go-cursos") {
				t.Errorf("a collection ausente não foi ao log: %q", logs.String())
			}
		})
	}
}

// DEV-1055: se todas as collections pedidas estão ausentes, a busca falha (500 genérico):
// não existe serviço nenhum a dizer que não atende ao filtro.
func TestSearchV3Filters_TodasAsCollectionsAusentesRespondemErro(t *testing.T) {
	f := newFilterSchemaTypesense(t, true)
	f.absentCollections = []string{"go-cursos"}
	logs := captureLog(t)

	w := getSearchV3(t, f, "collections=go-cursos")
	if w.Code != http.StatusInternalServerError {
		t.Fatalf("status %d, esperado 500; corpo: %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "Not found") || strings.Contains(w.Body.String(), "go-cursos") {
		t.Errorf("resposta vaza o erro interno: %s", w.Body.String())
	}
	if !strings.Contains(logs.String(), "go-cursos") {
		t.Errorf("o erro não foi ao log: %q", logs.String())
	}
}
