package handlers

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	v3 "github.com/prefeitura-rio/app-busca-search/internal/models/v3"
	"github.com/prefeitura-rio/app-busca-search/internal/search"
	"github.com/prefeitura-rio/app-busca-search/internal/search/adapter"
	"github.com/typesense/typesense-go/v3/typesense"
)

// scoreTextMatch monta o text_match de um serviço que casa um termo, como o Typesense 0.25+
// (src/index.cpp, text_match_type=max_score): tokens<<59 | best_field_score<<11 | peso<<3 |
// campos, com best_field_score = palavras<<40 | palavras<<32 | (255-typo)<<24 | 100<<16 |
// exato<<8 | (255-posição). Vale cerca de 5,8e17, a escala que o v2 mostra em staging.
func scoreTextMatch(typoCost, offset int64) int64 {
	const tokens, weight, fields = 1, 15, 4
	fieldScore := int64(tokens)<<40 | int64(tokens)<<32 | (255-typoCost)<<24 | 100<<16 | 1<<8 | (255 - offset)
	return tokens<<59 | fieldScore<<11 | weight<<3 | fields
}

// scoreTextTypesense responde ao /multi_search com os hits de cada collection, já na ordem do
// Typesense (text_match decrescente).
type scoreTextTypesense struct {
	hits   map[string][]scoreTextHit
	server *httptest.Server
}

type scoreTextHit struct {
	id, category string
	textMatch    int64
}

func newScoreTextTypesense(t *testing.T, hits map[string][]scoreTextHit) *scoreTextTypesense {
	t.Helper()
	f := &scoreTextTypesense{hits: hits}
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
			encoded := make([]string, 0, len(f.hits[collection]))
			for _, hit := range f.hits[collection] {
				doc, _ := json.Marshal(map[string]interface{}{
					"id":           hit.id,
					"nome_servico": "Serviço " + hit.id,
					"tema_geral":   hit.category,
					"status":       1,
				})
				encoded = append(encoded, fmt.Sprintf(`{"document":%s,"text_match":%d}`, doc, hit.textMatch))
			}
			results = append(results, fmt.Sprintf(`{"found":%d,"hits":[%s]}`, len(encoded), strings.Join(encoded, ",")))
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"results":[%s]}`, strings.Join(results, ","))
	}))
	t.Cleanup(f.server.Close)
	return f
}

type scorePopularity map[string]int

func (p scorePopularity) GetCategoryPopularity(category string) int { return p[category] }

// get faz a busca num Engine novo (o cache de busca é por Engine).
func (f *scoreTextTypesense) get(t *testing.T, popularity scorePopularity, query string) []searchV3Result {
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
		popularity,
		collections,
		"prefrio_services_base",
	)
	r := gin.New()
	r.GET("/api/v3/search", NewSearchHandlerV3(engine).Search)

	w := httptest.NewRecorder()
	r.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v3/search?"+query, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status %d, esperado 200; corpo: %s", w.Code, w.Body.String())
	}
	var body struct {
		Results []searchV3Result `json:"results"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("corpo não é JSON: %v; corpo: %s", err, w.Body.String())
	}
	return body.Results
}

type searchV3Result struct {
	ID         string `json:"id"`
	Collection string `json:"collection"`
	Score      struct {
		Final      float64 `json:"final"`
		Text       float64 `json:"text"`
		Hybrid     float64 `json:"hybrid"`
		Popularity float64 `json:"popularity"`
	} `json:"score"`
}

func resultIDs(results []searchV3Result) []string {
	ids := make([]string, len(results))
	for i, r := range results {
		ids[i] = r.ID
	}
	return ids
}

// serviçosDoQA reproduz o relato do DEV-1133: o Typesense devolve os serviços por relevância
// textual, e as categorias dos menos relevantes são as de maior popularidade (1.1, 1.09, 1.08).
func servicosDoQA() ([]scoreTextHit, scorePopularity) {
	return []scoreTextHit{
			{id: "1", category: "Tributos", textMatch: scoreTextMatch(0, 0)},
			{id: "2", category: "Tributos", textMatch: scoreTextMatch(0, 1)},
			{id: "3", category: "Saúde", textMatch: scoreTextMatch(0, 120)},
			{id: "4", category: "Transporte", textMatch: scoreTextMatch(0, 255)},
			{id: "5", category: "Educação", textMatch: scoreTextMatch(1, 0)},
		},
		scorePopularity{"Educação": 5000, "Transporte": 4500, "Saúde": 4000, "Tributos": 100}
}

const scoreTextQuery = "q=certidao&type=keyword&expand=false&recency=false&per_page=57"

// DEV-1133: com o text_match na escala real do Typesense, score.text varia entre os
// resultados e a ordem segue a relevância textual, não a popularidade da categoria.
func TestSearchV3_ScoreTextVariaEAOrdemSegueATextual(t *testing.T) {
	hits, popularity := servicosDoQA()
	f := newScoreTextTypesense(t, map[string][]scoreTextHit{"prefrio_services_base": hits})

	results := f.get(t, popularity, scoreTextQuery)

	if got, want := strings.Join(resultIDs(results), ","), "1,2,3,4,5"; got != want {
		t.Fatalf("ordem = %s, esperado %s (a do Typesense)", got, want)
	}
	if results[0].Score.Text != 1 {
		t.Errorf("score.text do melhor = %v, esperado 1", results[0].Score.Text)
	}
	for i := 1; i < len(results); i++ {
		if results[i].Score.Text <= 0 || results[i].Score.Text >= results[i-1].Score.Text {
			t.Errorf("score.text de %s = %v, esperado positivo e menor que o de %s (%v)", results[i].ID, results[i].Score.Text, results[i-1].ID, results[i-1].Score.Text)
		}
		if results[i].Score.Hybrid != results[i].Score.Text {
			t.Errorf("score.hybrid de %s = %v, esperado o score.text %v em keyword", results[i].ID, results[i].Score.Hybrid, results[i].Score.Text)
		}
	}
	if results[4].Score.Popularity <= results[0].Score.Popularity {
		t.Errorf("premissa do teste: o menos relevante deveria ser de categoria mais popular (%v vs %v)", results[4].Score.Popularity, results[0].Score.Popularity)
	}
}

// DEV-1133: um threshold entre 0 e 1 remove os resultados com score.text abaixo dele.
func TestSearchV3_ThresholdFiltraPeloScoreText(t *testing.T) {
	hits, popularity := servicosDoQA()
	f := newScoreTextTypesense(t, map[string][]scoreTextHit{"prefrio_services_base": hits})

	all := f.get(t, popularity, scoreTextQuery)

	for _, threshold := range []float64{0.3, 0.6, 0.7, 0.8, 0.99} {
		got := f.get(t, popularity, scoreTextQuery+"&threshold="+url.QueryEscape(fmt.Sprint(threshold)))

		var want []string
		for _, r := range all {
			if r.Score.Text >= threshold {
				want = append(want, r.ID)
			}
		}
		if strings.Join(resultIDs(got), ",") != strings.Join(want, ",") {
			t.Errorf("threshold=%v: %v, esperado os de score.text >= %v: %v", threshold, resultIDs(got), threshold, want)
		}
		for _, r := range got {
			if r.Score.Text < threshold {
				t.Errorf("threshold=%v: %s ficou com score.text %v, abaixo dele", threshold, r.ID, r.Score.Text)
			}
		}
	}

	if got := f.get(t, popularity, scoreTextQuery+"&threshold=0.6"); strings.Join(resultIDs(got), ",") != "1,2,3,4" {
		t.Errorf("threshold=0.6 devolveu %v, esperado 1,2,3,4: o de um typo sai", resultIDs(got))
	}
	if got := f.get(t, popularity, scoreTextQuery+"&threshold=0.75"); strings.Join(resultIDs(got), ",") != "1,2" {
		t.Errorf("threshold=0.75 devolveu %v, esperado 1,2", resultIDs(got))
	}
	if got := f.get(t, popularity, scoreTextQuery+"&threshold=0.99"); len(got) != 1 || got[0].ID != "1" {
		t.Errorf("threshold=0.99 devolveu %v, esperado só o melhor (1)", resultIDs(got))
	}
}

// DEV-1133: o text_match tem a mesma escala em todas as collections. O melhor hit da busca
// inteira vale 1, o melhor da outra collection fica abaixo, e o empate entre collections
// segue sempre a mesma ordem (a das collections), qualquer que seja a ordem pedida.
func TestSearchV3_ScoreTextUsaOMelhorDeTodasAsCollections(t *testing.T) {
	f := newScoreTextTypesense(t, map[string][]scoreTextHit{
		"colecao-a": {
			{id: "a1", category: "Tributos", textMatch: scoreTextMatch(0, 0)},
			{id: "a2", category: "Tributos", textMatch: scoreTextMatch(0, 30)},
		},
		"colecao-b": {
			{id: "b1", category: "Tributos", textMatch: scoreTextMatch(0, 0)},
			{id: "b2", category: "Tributos", textMatch: scoreTextMatch(1, 0)},
		},
	})

	for _, collections := range []string{"colecao-a,colecao-b", "colecao-b,colecao-a"} {
		for attempt := 0; attempt < 10; attempt++ {
			results := f.get(t, nil, scoreTextQuery+"&collections="+collections)

			if got, want := strings.Join(resultIDs(results), ","), "a1,b1,a2,b2"; got != want {
				t.Fatalf("collections=%s: ordem = %s, esperado %s", collections, got, want)
			}
			if results[0].Score.Text != 1 || results[1].Score.Text != 1 {
				t.Errorf("os dois empatados no melhor text_match deveriam valer 1: %v e %v", results[0].Score.Text, results[1].Score.Text)
			}
			if results[3].Score.Text >= 0.5 {
				t.Errorf("b2 (um typo) tem score.text %v, esperado abaixo de 0.5: a referência deveria ser a do melhor da busca", results[3].Score.Text)
			}
		}
	}
}
