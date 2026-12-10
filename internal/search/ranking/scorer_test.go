package ranking

import (
	"testing"

	v3 "github.com/prefeitura-rio/app-busca-search/internal/models/v3"
)

// popularityStub devolve a popularidade de cada categoria (0 para as que não conhece).
type popularityStub map[string]int

func (p popularityStub) GetCategoryPopularity(category string) int { return p[category] }

// keywordConfig é a busca do QA do DEV-1133: type=keyword, expand=false, recency=false.
func keywordConfig() *v3.SearchConfig {
	config := v3.DefaultHumanConfig()
	config.EnableExpansion = false
	config.RecencyBoost = false
	return config
}

func textMatchHit(title, category string, textMatch int64) Hit {
	return Hit{
		Document:  map[string]interface{}{"nome_servico": title, "tema_geral": category},
		TextMatch: &textMatch,
	}
}

// DEV-1133: hits com text_match na escala real do Typesense (cerca de 5,8e17) têm score.text
// diferente entre si, o melhor vale 1 e o tipo keyword usa o score textual como híbrido.
func TestScorer_ScoreTextVariaComTextMatchRealDoTypesense(t *testing.T) {
	hits := []Hit{
		textMatchHit("A", "Tributos", bestOneToken.value()),
		textMatchHit("B", "Tributos", textMatchFields{tokens: 1, verbatim: 1, offset: 12, weight: 15, fields: 4}.value()),
		textMatchHit("C", "Tributos", textMatchFields{tokens: 1, verbatim: 1, offset: 200, weight: 11, fields: 1}.value()),
		textMatchHit("D", "Tributos", textMatchFields{tokens: 1, typoCost: 1, verbatim: 1, offset: 0, weight: 15, fields: 4}.value()),
	}

	scorer := NewScorer(keywordConfig())
	scorer.PrepareNormalization(hits)

	var previous *ScoreResult
	for i, hit := range hits {
		got := scorer.Calculate(hit, v3.SearchTypeKeyword)
		if i == 0 && got.TextScore != 1 {
			t.Errorf("melhor hit: TextScore = %v, esperado 1", got.TextScore)
		}
		if got.TextScore <= 0 || got.TextScore > 1 {
			t.Errorf("hit %d: TextScore = %v, esperado em (0, 1]", i, got.TextScore)
		}
		if got.HybridScore != got.TextScore {
			t.Errorf("hit %d: HybridScore = %v, esperado o TextScore %v em keyword", i, got.HybridScore, got.TextScore)
		}
		if previous != nil && got.TextScore >= previous.TextScore {
			t.Errorf("hit %d: TextScore = %v, esperado menor que o do hit anterior (%v)", i, got.TextScore, previous.TextScore)
		}
		previous = got
	}
}

// DEV-1133: o score textual é relativo ao melhor hit que a engine informa, mesmo que ele
// seja de outra collection.
func TestScorer_SetTextReferenceUsaOMelhorDeTodasAsCollections(t *testing.T) {
	best := bestOneToken.value()
	own := textMatchFields{tokens: 1, typoCost: 1, verbatim: 1, weight: 15, fields: 4}.value()
	hits := []Hit{textMatchHit("A", "Tributos", own)}

	scorer := NewScorer(keywordConfig())
	scorer.PrepareNormalization(hits)
	if got := scorer.Calculate(hits[0], v3.SearchTypeKeyword).TextScore; got != 1 {
		t.Errorf("sozinho na collection, TextScore = %v, esperado 1", got)
	}

	scorer.SetTextReference(best)
	got := scorer.Calculate(hits[0], v3.SearchTypeKeyword).TextScore
	if got >= 0.5 {
		t.Errorf("com o melhor de outra collection, TextScore = %v, esperado abaixo de 0.5", got)
	}
}

// DEV-1133: em hybrid, o termo de texto da fórmula alpha*text + (1-alpha)*vector deixa de ser
// constante: dois hits com a mesma distância vetorial e text_match diferente têm hybrid
// diferente, e o que tem mais relevância textual fica à frente.
func TestScorer_HibridoUsaOScoreTextualQueVaria(t *testing.T) {
	config := keywordConfig()
	config.Alpha = 0.4

	vectorDistance, farDistance := float32(0.2), float32(0.6)
	textMatchHitWithVector := func(title string, textMatch int64, distance float32) Hit {
		hit := textMatchHit(title, "Tributos", textMatch)
		hit.VectorDistance = &distance
		return hit
	}
	hits := []Hit{
		textMatchHitWithVector("A", bestOneToken.value(), vectorDistance),
		textMatchHitWithVector("B", textMatchFields{tokens: 1, verbatim: 1, offset: 200, weight: 15, fields: 4}.value(), vectorDistance),
		textMatchHitWithVector("C", bestOneToken.value(), farDistance),
	}

	scorer := NewScorer(config)
	scorer.PrepareNormalization(hits)
	a := scorer.Calculate(hits[0], v3.SearchTypeHybrid)
	b := scorer.Calculate(hits[1], v3.SearchTypeHybrid)

	if a.VectorScore != b.VectorScore || a.VectorScore <= 0 {
		t.Fatalf("premissa do teste: A e B têm a mesma similaridade vetorial positiva, e são %v e %v", a.VectorScore, b.VectorScore)
	}
	if a.TextScore != 1 || b.TextScore >= a.TextScore {
		t.Errorf("TextScore de A = %v e de B = %v, esperado 1 e menor que 1", a.TextScore, b.TextScore)
	}
	for name, got := range map[string]*ScoreResult{"A": a, "B": b} {
		want := config.Alpha*got.TextScore + (1-config.Alpha)*got.VectorScore
		if got.HybridScore != want {
			t.Errorf("HybridScore de %s = %v, esperado alpha*text + (1-alpha)*vector = %v", name, got.HybridScore, want)
		}
	}
	if b.HybridScore >= a.HybridScore {
		t.Errorf("HybridScore de B (%v) deveria ser menor que o de A (%v): mesma similaridade vetorial, menos relevância textual", b.HybridScore, a.HybridScore)
	}
}

func TestBestTextMatch(t *testing.T) {
	small, big := int64(10), int64(20)
	if got := BestTextMatch(nil); got != 0 {
		t.Errorf("sem hits = %d, esperado 0", got)
	}
	hits := []Hit{{Document: map[string]interface{}{}}, {TextMatch: &small}, {TextMatch: &big}, {TextMatch: &small}}
	if got := BestTextMatch(hits); got != big {
		t.Errorf("BestTextMatch = %d, esperado %d", got, big)
	}
}

func scoredDocuments(scorer *Scorer, config *v3.SearchConfig, hits []Hit) []v3.Document {
	scorer.PrepareNormalization(hits)
	docs := make([]v3.Document, 0, len(hits))
	for _, hit := range hits {
		score := scorer.CalculateWithQuery(hit, v3.SearchTypeKeyword, "certidao")
		docs = append(docs, v3.Document{
			ID:    hit.Document["nome_servico"].(string),
			Title: hit.Document["nome_servico"].(string),
			Score: v3.ScoreInfo{
				Final:      score.FinalScore,
				Text:       score.TextScore,
				Hybrid:     score.HybridScore,
				Popularity: score.PopularityScore,
			},
		})
	}
	return docs
}

// DEV-1133: a ordem segue a relevância textual do Typesense, não a popularidade da categoria:
// os hits chegam do Typesense em ordem de text_match, e as categorias dos piores são as mais
// populares (1.1, 1.09, 1.08), como no relato do QA.
func TestScorer_OrdemSegueARelevanciaEnaoAPopularidade(t *testing.T) {
	config := keywordConfig()
	popularity := popularityStub{"Educação": 5000, "Transporte": 4500, "Saúde": 4000, "Tributos": 100}
	hits := []Hit{
		textMatchHit("Serviço 1", "Tributos", bestOneToken.value()),
		textMatchHit("Serviço 2", "Tributos", textMatchFields{tokens: 1, verbatim: 1, offset: 1, weight: 15, fields: 4}.value()),
		textMatchHit("Serviço 3", "Saúde", textMatchFields{tokens: 1, verbatim: 1, offset: 120, weight: 15, fields: 4}.value()),
		textMatchHit("Serviço 4", "Transporte", textMatchFields{tokens: 1, verbatim: 1, offset: 255, weight: 15, fields: 4}.value()),
		textMatchHit("Serviço 5", "Educação", textMatchFields{tokens: 1, typoCost: 1, verbatim: 1, offset: 0, weight: 15, fields: 4}.value()),
	}

	scorer := NewScorerWithPopularity(config, popularity)
	docs := scoredDocuments(scorer, config, hits)
	scorer.RankDocuments(docs)

	want := []string{"Serviço 1", "Serviço 2", "Serviço 3", "Serviço 4", "Serviço 5"}
	for i, doc := range docs {
		if doc.ID != want[i] {
			t.Fatalf("posição %d = %s, esperado %s (ordem: %v)", i, doc.ID, want[i], idsOf(docs))
		}
	}
	for i := 1; i < len(docs); i++ {
		if docs[i].Score.Text >= docs[i-1].Score.Text {
			t.Errorf("score.text de %s (%v) não é menor que o de %s (%v)", docs[i].ID, docs[i].Score.Text, docs[i-1].ID, docs[i-1].Score.Text)
		}
	}
	if docs[4].Score.Popularity <= docs[0].Score.Popularity {
		t.Errorf("premissa do teste: o pior hit deveria ser de categoria mais popular (%v vs %v)", docs[4].Score.Popularity, docs[0].Score.Popularity)
	}
}

// A popularidade da categoria (no máximo +10%) só reordena resultados de relevância textual
// próxima, como a posição do termo no campo, que o Typesense já tratou como quase empate.
func TestScorer_PopularidadeAjustaApenasRelevanciasProximas(t *testing.T) {
	config := keywordConfig()
	popularity := popularityStub{"Saúde": 4000, "Tributos": 100}
	hits := []Hit{
		textMatchHit("Melhor", "Tributos", bestOneToken.value()),
		textMatchHit("Serviço 1", "Tributos", textMatchFields{tokens: 1, verbatim: 1, offset: 5, weight: 15, fields: 4}.value()),
		textMatchHit("Serviço 2", "Saúde", textMatchFields{tokens: 1, verbatim: 1, offset: 40, weight: 15, fields: 4}.value()),
	}

	scorer := NewScorerWithPopularity(config, popularity)
	docs := scoredDocuments(scorer, config, hits)
	scorer.RankDocuments(docs)

	if got := idsOf(docs); got[0] != "Melhor" || got[1] != "Serviço 2" || got[2] != "Serviço 1" {
		t.Errorf("ordem = %v, esperado o melhor à frente e, no quase empate, a categoria popular", got)
	}
	if docs[1].Score.Text >= docs[2].Score.Text {
		t.Errorf("premissa do teste: o 2º deveria ter o menor score.text (%v vs %v)", docs[1].Score.Text, docs[2].Score.Text)
	}
	if gap := docs[2].Score.Text / docs[1].Score.Text; gap >= 1.1 {
		t.Errorf("score.text difere em %.3fx, mais que os 10%% da popularidade", gap)
	}
}

func idsOf(docs []v3.Document) []string {
	ids := make([]string, len(docs))
	for i, doc := range docs {
		ids[i] = doc.ID
	}
	return ids
}

// Documentos com o mesmo score ficam na ordem em que chegaram (a do Typesense).
func TestRankDocuments_EmpateMantemAOrdemDeChegada(t *testing.T) {
	scorer := NewScorer(keywordConfig())
	docs := make([]v3.Document, 0, 40)
	for i := 0; i < 40; i++ {
		docs = append(docs, v3.Document{ID: string(rune('A'+i%26)) + string(rune('a'+i/26)), Score: v3.ScoreInfo{Final: 1}})
	}
	want := idsOf(docs)

	scorer.RankDocuments(docs)

	for i, id := range idsOf(docs) {
		if id != want[i] {
			t.Fatalf("posição %d = %s, esperado %s: o empate trocou a ordem de chegada", i, id, want[i])
		}
	}
}

// DEV-1133: um threshold entre 0 e 1 remove os resultados com score.text abaixo dele, em
// keyword, e mantém os que o igualam ou passam.
func TestFilterByThreshold_KeywordUsaOScoreTextual(t *testing.T) {
	config := keywordConfig()
	hits := []Hit{
		textMatchHit("melhor", "Tributos", bestOneToken.value()),
		textMatchHit("posição 12", "Tributos", textMatchFields{tokens: 1, verbatim: 1, offset: 12, weight: 15, fields: 4}.value()),
		textMatchHit("posição 200", "Tributos", textMatchFields{tokens: 1, verbatim: 1, offset: 200, weight: 15, fields: 4}.value()),
		textMatchHit("um typo", "Tributos", textMatchFields{tokens: 1, typoCost: 1, verbatim: 1, weight: 15, fields: 4}.value()),
	}
	scorer := NewScorer(config)
	docs := scoredDocuments(scorer, config, hits)

	tests := []struct {
		threshold float64
		want      []string
	}{
		{0, []string{"melhor", "posição 12", "posição 200", "um typo"}},
		{0.3, []string{"melhor", "posição 12", "posição 200", "um typo"}},
		{0.6, []string{"melhor", "posição 12", "posição 200"}},
		{0.7, []string{"melhor", "posição 12"}},
		{0.99, []string{"melhor"}},
		{1, []string{"melhor"}},
	}
	for _, tt := range tests {
		got := scorer.FilterByThreshold(append([]v3.Document(nil), docs...), tt.threshold, v3.SearchTypeKeyword)
		if len(got) != len(tt.want) {
			t.Errorf("threshold %v: %v, esperado %v", tt.threshold, idsOf(got), tt.want)
			continue
		}
		for i, doc := range got {
			if doc.ID != tt.want[i] {
				t.Errorf("threshold %v: %v, esperado %v", tt.threshold, idsOf(got), tt.want)
				break
			}
			if doc.Score.Text < tt.threshold {
				t.Errorf("threshold %v: %s ficou com score.text %v, abaixo dele", tt.threshold, doc.ID, doc.Score.Text)
			}
		}
	}
}
