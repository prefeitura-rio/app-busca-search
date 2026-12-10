package ranking

import "math"

// Normalizer normaliza scores para escala 0-1
type Normalizer struct {
	// Para normalização min-max de vetores
	minVectorDist float64
	maxVectorDist float64
	maxSimilarity float64

	// Melhor text_match da busca: o resultado de referência (score 1.0) da normalização textual
	bestTextMatch int64
}

// NewNormalizer cria um novo normalizer
func NewNormalizer() *Normalizer {
	return &Normalizer{}
}

// SetVectorBounds define os limites para normalização de distância vetorial
func (n *Normalizer) SetVectorBounds(minDist, maxDist float64) {
	n.minVectorDist = minDist
	n.maxVectorDist = maxDist
	// Similaridade absoluta do melhor resultado
	n.maxSimilarity = 1.0 - (minDist / 2.0)
}

// SetTextReference define o melhor text_match da busca, que vale 1.0 em NormalizeTextMatch.
func (n *Normalizer) SetTextReference(best int64) {
	n.bestTextMatch = best
}

// NormalizeTextMatch normaliza o text_match do Typesense para 0-1, relativo ao melhor
// resultado da busca (SetTextReference).
//
// O text_match não é uma escala com teto: é um inteiro de 64 bits que o Typesense monta com
// os critérios de ranking em ordem de importância (termos casados, typos, proximidade,
// correspondência exata, posição do termo, peso do campo, campos casados), então vale cerca
// de 5,8e17 para um único termo e passa de 1e18 com dois. Uma divisão por um teto fixo
// satura em 1.0 e uma razão simples para o melhor deixa todos os resultados em 0,99999...,
// porque o que separa dois serviços do mesmo termo está nos bits baixos.
//
// A nota é 1 - ln(1 + d) / ln(1 + melhor), com d a distância (em inteiros, para não perder os
// bits baixos) entre o text_match do resultado e o melhor: empatar com o melhor vale 1.0, e
// quanto mais alto o critério em que o resultado perde, menor a nota (campos casados e peso do
// campo ficam acima de 0.85, a posição do termo acima de 0.65, um typo perto de 0.4 e um termo
// a menos perto de 0). Sem text_match (0) a nota é 0.
func (n *Normalizer) NormalizeTextMatch(textMatch int64) float64 {
	if textMatch <= 0 {
		return 0.0
	}
	if textMatch >= n.bestTextMatch {
		// É o melhor (ou não há referência: o próprio resultado é a referência)
		return 1.0
	}
	distance := n.bestTextMatch - textMatch
	return 1.0 - math.Log1p(float64(distance))/math.Log1p(float64(n.bestTextMatch))
}

// MinMaxNormalizeVector normaliza vector_distance usando min-max
// Retorna similaridade onde: melhor resultado = maxSimilarity, pior = 0
func (n *Normalizer) MinMaxNormalizeVector(distance float64) float64 {
	if n.maxVectorDist <= n.minVectorDist {
		// Edge case: todos iguais
		return n.maxSimilarity
	}

	// Proporção inversa (menor distância = maior similaridade)
	proportion := 1.0 - ((distance - n.minVectorDist) / (n.maxVectorDist - n.minVectorDist))
	similarity := proportion * n.maxSimilarity

	return math.Max(0.0, math.Min(n.maxSimilarity, similarity))
}

// NormalizeVectorSimple normaliza distância vetorial de forma simples
// similarity = 1 - (distance / 2)
func (n *Normalizer) NormalizeVectorSimple(distance float64) float64 {
	similarity := 1.0 - (distance / 2.0)
	return math.Max(0.0, math.Min(1.0, similarity))
}
