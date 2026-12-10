package query

import (
	"context"
	"strings"

	"github.com/prefeitura-rio/app-busca-search/internal/search/synonyms"
)

// ExpandedQuery representa uma query expandida.
//
// A expansão por sinônimos amplia a busca: a busca da query do cidadão (QueryString) nunca
// muda, e cada sinônimo vira uma busca alternativa (Alternatives) cujos resultados se somam aos
// dela. Juntar os sinônimos à query do cidadão numa string só estreitaria a busca, porque o
// Typesense exige todos os termos da query.
type ExpandedQuery struct {
	Original      string   // query original
	Normalized    string   // query normalizada
	Tokens        []string // tokens originais
	ExpandedTerms []string // termos após expansão (tokens originais e sinônimos), para query.expanded da resposta
	QueryString   string   // a query do cidadão (tokens sem stopwords): busca principal, embedding e boost de título
	Alternatives  []string // a query do cidadão reescrita com um sinônimo; cada uma é uma busca a somar
}

// Expander expande queries com sinônimos
type Expander struct {
	synonymService *synonyms.Service
	maxExpansions  int
}

// NewExpander cria um novo expander
func NewExpander(synonymService *synonyms.Service, maxExpansions int) *Expander {
	if maxExpansions <= 0 {
		maxExpansions = 5
	}
	return &Expander{
		synonymService: synonymService,
		maxExpansions:  maxExpansions,
	}
}

// Expand expande a query com sinônimos
func (e *Expander) Expand(ctx context.Context, parsed *ParsedQuery) *ExpandedQuery {
	x := newExpansion(parsed.Tokens, e.maxExpansions)
	x.expandTokens(parsed.Tokens)
	return x.result(parsed, e.buildQueryString(parsed.Tokens))
}

// ExpandSimple expande sem usar serviço de sinônimos (usa dados locais)
func (e *Expander) ExpandSimple(parsed *ParsedQuery) *ExpandedQuery {
	x := newExpansion(parsed.Tokens, e.maxExpansions)

	// FASE 1: Tenta expansão por frase completa primeiro
	// Isso permite "imposto predial" -> "iptu" e vice-versa
	if phraseSyns := synonyms.FindSynonymsByPhrase(parsed.Normalized); len(phraseSyns) > 0 {
		// O sinônimo da frase substitui a query inteira
		for _, syn := range phraseSyns {
			x.add(syn, syn)
		}
	} else {
		// FASE 2: Expansão token por token (comportamento original)
		x.expandTokens(parsed.Tokens)
	}

	return x.result(parsed, e.buildQueryString(parsed.Tokens))
}

// buildQueryString constrói a string de busca
func (e *Expander) buildQueryString(terms []string) string {
	if len(terms) == 0 {
		return "*"
	}
	return strings.Join(terms, " ")
}

// expansion acumula os termos expandidos e as buscas alternativas de uma query, respeitando o
// limite de sinônimos acrescentados.
type expansion struct {
	seen         map[string]bool
	terms        []string
	alternatives []string
	added        int
	max          int
}

// newExpansion começa a expansão com os tokens originais.
func newExpansion(tokens []string, max int) *expansion {
	x := &expansion{seen: make(map[string]bool), max: max}
	for _, token := range tokens {
		if !x.seen[token] {
			x.seen[token] = true
			x.terms = append(x.terms, token)
		}
	}
	return x
}

// add acrescenta um sinônimo aos termos expandidos e a query reescrita com ele às alternativas.
// Sinônimo repetido, ou além do limite, não entra.
func (x *expansion) add(synonym, rewritten string) {
	if x.seen[synonym] || x.added >= x.max {
		return
	}
	x.seen[synonym] = true
	x.terms = append(x.terms, synonym)
	x.alternatives = append(x.alternatives, rewritten)
	x.added++
}

// expandTokens acrescenta os sinônimos de cada token. A alternativa de um sinônimo é a query do
// cidadão com aquele token trocado por ele: os demais termos continuam exigidos.
func (x *expansion) expandTokens(tokens []string) {
	for i, token := range tokens {
		if x.added >= x.max {
			break
		}

		for _, syn := range synonyms.FindSynonyms(token) {
			rewritten := make([]string, len(tokens))
			copy(rewritten, tokens)
			rewritten[i] = syn
			x.add(syn, strings.Join(rewritten, " "))
		}
	}
}

func (x *expansion) result(parsed *ParsedQuery, queryString string) *ExpandedQuery {
	if len(parsed.Tokens) == 0 {
		// Sem termo a buscar a query é "*" e já casa todos os serviços: não há o que alargar.
		x.alternatives = nil
	}
	return &ExpandedQuery{
		Original:      parsed.Original,
		Normalized:    parsed.Normalized,
		Tokens:        parsed.Tokens,
		ExpandedTerms: x.terms,
		QueryString:   queryString,
		Alternatives:  x.alternatives,
	}
}
