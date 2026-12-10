package ranking

import (
	"math"
	"sort"
	"testing"
)

// textMatchFields descreve o que o Typesense 0.25+ empacota no text_match de um resultado
// (src/index.cpp, text_match_type=max_score, e include/match_score.h).
type textMatchFields struct {
	tokens   int64 // termos da busca casados
	typoCost int64 // custo de typos do casamento (0 = exato)
	verbatim int64 // 1 quando o campo é exatamente o termo
	offset   int64 // posição do termo no campo (0 = início)
	weight   int64 // peso do melhor campo (até 15)
	fields   int64 // campos em que o termo casou (até 7)
}

// value monta o inteiro como o Typesense:
//
//	tokens<<59 | best_field_score<<11 | best_field_weight<<3 | fields_matched
//
// com best_field_score = unique_words<<40 | words_present<<32 | (255-typo)<<24 |
// (100-distância)<<16 | verbatim<<8 | (255-posição). Para um termo, vale cerca de 5,8e17.
func (f textMatchFields) value() int64 {
	words := f.tokens
	fieldScore := words<<40 | words<<32 | (255-f.typoCost)<<24 | 100<<16 | f.verbatim<<8 | (255 - f.offset)
	return f.tokens<<59 | fieldScore<<11 | f.weight<<3 | f.fields
}

// bestOneToken é o melhor resultado de uma busca de um termo: o termo no início do título.
var bestOneToken = textMatchFields{tokens: 1, verbatim: 1, offset: 0, weight: 15, fields: 4}

func normalizerWithBest(best int64) *Normalizer {
	n := NewNormalizer()
	n.SetTextReference(best)
	return n
}

// DEV-1133: com o text_match na escala real do Typesense, o score textual não satura em 1 e
// cada critério de ranking tem o seu peso.
func TestNormalizeTextMatch_EscalaRealDoTypesense(t *testing.T) {
	best := bestOneToken.value()
	if best < 5e17 {
		t.Fatalf("o text_match de um termo deveria estar na escala de 1e17, é %d", best)
	}

	twoTokens := textMatchFields{tokens: 2, verbatim: 1, offset: 0, weight: 15, fields: 4}

	tests := []struct {
		name      string
		best      int64
		textMatch int64
		min, max  float64
	}{
		{"empate com o melhor", best, best, 1, 1},
		{"um campo a menos casado", best, textMatchFields{tokens: 1, verbatim: 1, weight: 15, fields: 3}.value(), 0.97, 1},
		{"campo de peso menor", best, textMatchFields{tokens: 1, verbatim: 1, weight: 11, fields: 4}.value(), 0.9, 0.97},
		{"termo uma posição adiante", best, textMatchFields{tokens: 1, verbatim: 1, offset: 1, weight: 15, fields: 4}.value(), 0.8, 0.83},
		{"termo trinta posições adiante", best, textMatchFields{tokens: 1, verbatim: 1, offset: 30, weight: 15, fields: 4}.value(), 0.7, 0.75},
		{"termo no fim do campo", best, textMatchFields{tokens: 1, verbatim: 1, offset: 255, weight: 15, fields: 4}.value(), 0.65, 0.7},
		{"campo que não é só o termo", best, textMatchFields{tokens: 1, verbatim: 0, offset: 0, weight: 15, fields: 4}.value(), 0.65, 0.7},
		{"um typo", best, textMatchFields{tokens: 1, typoCost: 1, verbatim: 1, weight: 15, fields: 4}.value(), 0.35, 0.45},
		{"dois typos", best, textMatchFields{tokens: 1, typoCost: 2, verbatim: 1, weight: 15, fields: 4}.value(), 0.35, 0.45},
		{"um termo a menos", twoTokens.value(), textMatchFields{tokens: 1, verbatim: 1, weight: 15, fields: 4}.value(), 0, 0.05},
		{"sem text_match", best, 0, 0, 0},
		{"text_match negativo", best, -1, 0, 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := normalizerWithBest(tt.best).NormalizeTextMatch(tt.textMatch)
			if got < tt.min || got > tt.max {
				t.Errorf("NormalizeTextMatch(%d) = %v, esperado entre %v e %v", tt.textMatch, got, tt.min, tt.max)
			}
		})
	}
}

// DEV-1133: os dois text_match de exemplo da documentação do Typesense (1 termo, 1 campo)
// têm notas diferentes. Antes, os dois davam 1 (log1p(x) / log1p(100000) passa de 1).
func TestNormalizeTextMatch_ExemplosDaDocumentacaoDoTypesense(t *testing.T) {
	const best, other = int64(578730123365711993), int64(578730123365187705)

	n := normalizerWithBest(best)
	if got := n.NormalizeTextMatch(best); got != 1 {
		t.Errorf("melhor = %v, esperado 1", got)
	}
	got := n.NormalizeTextMatch(other)
	if got <= 0.6 || got >= 0.7 {
		t.Errorf("segundo = %v, esperado entre 0.6 e 0.7", got)
	}
}

// DEV-1133: a distância ao melhor é calculada em inteiros. Em float64 (53 bits de mantissa),
// 5,8e17 e 5,8e17 - 1 são o mesmo número, e a diferença nos bits baixos sumiria.
func TestNormalizeTextMatch_PreservaOsBitsBaixos(t *testing.T) {
	best := bestOneToken.value()
	n := normalizerWithBest(best)

	if float64(best) != float64(best-1) {
		t.Fatalf("premissa do teste: %d e %d deveriam ser o mesmo float64", best, best-1)
	}
	got := n.NormalizeTextMatch(best - 1)
	if got >= 1 || got < 0.98 {
		t.Errorf("NormalizeTextMatch(melhor-1) = %v, esperado abaixo de 1 e acima de 0.98", got)
	}
}

// DEV-1133: quanto menor o text_match, menor a nota, sem empate entre valores diferentes e
// sempre dentro de (0, 1].
func TestNormalizeTextMatch_MonotonicaEmZeroUm(t *testing.T) {
	best := bestOneToken.value()
	n := normalizerWithBest(best)

	var values []int64
	for _, offset := range []int64{0, 1, 2, 10, 100, 255} {
		for _, weight := range []int64{15, 14, 11, 3} {
			for _, fields := range []int64{1, 2, 4} {
				for _, typo := range []int64{0, 1, 2} {
					values = append(values, textMatchFields{tokens: 1, typoCost: typo, verbatim: 1, offset: offset, weight: weight, fields: fields}.value())
				}
			}
		}
	}
	sort.Slice(values, func(i, j int) bool { return values[i] > values[j] })

	previousValue, previousScore := int64(math.MaxInt64), 2.0
	for _, value := range values {
		score := n.NormalizeTextMatch(value)
		if score <= 0 || score > 1 {
			t.Fatalf("NormalizeTextMatch(%d) = %v, fora de (0, 1]", value, score)
		}
		if value < previousValue && score >= previousScore {
			t.Fatalf("NormalizeTextMatch(%d) = %v não é menor que a nota %v de um text_match maior (%d)", value, score, previousScore, previousValue)
		}
		previousValue, previousScore = value, score
	}
}

// Sem referência (nenhuma busca preparou o normalizer), o próprio resultado é o melhor; um
// text_match acima da referência também vale 1.
func TestNormalizeTextMatch_SemReferenciaEAcimaDela(t *testing.T) {
	best := bestOneToken.value()

	if got := NewNormalizer().NormalizeTextMatch(best); got != 1 {
		t.Errorf("sem referência = %v, esperado 1", got)
	}
	if got := NewNormalizer().NormalizeTextMatch(0); got != 0 {
		t.Errorf("sem referência e sem text_match = %v, esperado 0", got)
	}
	if got := normalizerWithBest(best).NormalizeTextMatch(best + 1000); got != 1 {
		t.Errorf("acima da referência = %v, esperado 1", got)
	}
}
