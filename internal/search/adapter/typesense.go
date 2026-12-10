package adapter

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/prefeitura-rio/app-busca-search/internal/models/v3"
	"github.com/prefeitura-rio/app-busca-search/internal/search/ranking"
	"github.com/typesense/typesense-go/v3/typesense"
	"github.com/typesense/typesense-go/v3/typesense/api"
)

// TypesenseAdapter encapsula operacoes com Typesense
type TypesenseAdapter struct {
	client     *typesense.Client
	httpClient *http.Client
	baseURL    string
	apiKey     string
}

// NewTypesenseAdapter cria um novo adapter para Typesense
func NewTypesenseAdapter(client *typesense.Client, baseURL, apiKey string) *TypesenseAdapter {
	return &TypesenseAdapter{
		client:     client,
		httpClient: &http.Client{Timeout: 60 * time.Second},
		baseURL:    baseURL,
		apiKey:     apiKey,
	}
}

// SearchResult representa resultado de uma busca
type SearchResult struct {
	Hits       []ranking.Hit
	TotalFound int
	// HasMore diz que o Typesense tem hits depois da página pedida, na busca principal ou em
	// alguma alternativa (found maior que page*per_page): quem precisa de todos os hits
	// continua na página seguinte.
	HasMore bool
}

// SearchError é a falha de uma busca individual de um multi_search. O Typesense responde
// HTTP 200 ao lote e põe code e error no resultado da busca que falhou (por exemplo, filtro
// por um campo que não existe no schema da collection).
type SearchError struct {
	Collection string
	Code       int
	Message    string
}

func (e *SearchError) Error() string {
	return fmt.Sprintf("busca em %s falhou (code %d): %s", e.Collection, e.Code, e.Message)
}

// KeywordSearch executa busca textual
func (t *TypesenseAdapter) KeywordSearch(
	ctx context.Context,
	collection string,
	query string,
	config *v3.SearchConfig,
	page, perPage int,
	filters map[string]interface{},
) (*SearchResult, error) {
	prioritizeExact := true
	prioritizePos := true
	numTypos := fmt.Sprintf("%d", config.NumTypos)

	queryBy := strings.Join(config.QueryBy, ",")
	weights := make([]string, len(config.QueryWeights))
	for i, w := range config.QueryWeights {
		weights[i] = fmt.Sprintf("%d", w)
	}
	queryByWeights := strings.Join(weights, ",")

	searchParams := &api.SearchCollectionParams{
		Q:                       &query,
		QueryBy:                 &queryBy,
		QueryByWeights:          &queryByWeights,
		PerPage:                 &perPage,
		Page:                    &page,
		PrioritizeExactMatch:    &prioritizeExact,
		PrioritizeTokenPosition: &prioritizePos,
		NumTypos:                &numTypos,
		SortBy:                  strPtr("_text_match:desc"),
		ExhaustiveSearch:        boolPtr(true),
	}

	// Aplica filtros
	filterBy := t.buildFilterBy(filters)
	if filterBy != "" {
		searchParams.FilterBy = &filterBy
	}

	result, err := t.client.Collection(collection).Documents().Search(ctx, searchParams)
	if err != nil {
		return nil, fmt.Errorf("erro na busca keyword: %w", err)
	}

	return t.transformResult(result), nil
}

// HybridSearch executa busca hibrida (texto + vetor)
func (t *TypesenseAdapter) HybridSearch(
	ctx context.Context,
	collection string,
	query string,
	embedding []float32,
	config *v3.SearchConfig,
	page, perPage int,
	filters map[string]interface{},
) (*SearchResult, error) {
	// Formata embedding
	embeddingStr := make([]string, len(embedding))
	for i, v := range embedding {
		embeddingStr[i] = fmt.Sprintf("%.6f", v)
	}
	vectorQuery := fmt.Sprintf("%s:([%s], alpha:%.2f)", config.EmbeddingField, strings.Join(embeddingStr, ","), config.Alpha)

	// Query textual
	queryBy := strings.Join(config.QueryBy, ",")
	weights := make([]string, len(config.QueryWeights))
	for i, w := range config.QueryWeights {
		weights[i] = fmt.Sprintf("%d", w)
	}
	queryByWeights := strings.Join(weights, ",")

	// Monta body para multi_search
	searchBody := map[string]interface{}{
		"collection":                collection,
		"q":                         query,
		"query_by":                  queryBy,
		"query_by_weights":          queryByWeights,
		"vector_query":              vectorQuery,
		"per_page":                  perPage,
		"page":                      page,
		"prioritize_exact_match":    true,
		"prioritize_token_position": true,
	}

	// Aplica filtros
	filterBy := t.buildFilterBy(filters)
	if filterBy != "" {
		searchBody["filter_by"] = filterBy
	}

	multiSearchBody := map[string]interface{}{
		"searches": []interface{}{searchBody},
	}

	return t.executeMultiSearch(ctx, multiSearchBody)
}

// SemanticSearch executa busca puramente vetorial
func (t *TypesenseAdapter) SemanticSearch(
	ctx context.Context,
	collection string,
	embedding []float32,
	config *v3.SearchConfig,
	page, perPage int,
	filters map[string]interface{},
) (*SearchResult, error) {
	// Formata embedding
	embeddingStr := make([]string, len(embedding))
	for i, v := range embedding {
		embeddingStr[i] = fmt.Sprintf("%.6f", v)
	}
	vectorQuery := fmt.Sprintf("%s:([%s], alpha:1.0)", config.EmbeddingField, strings.Join(embeddingStr, ","))

	// Monta body para multi_search
	searchBody := map[string]interface{}{
		"collection":   collection,
		"q":            "*",
		"vector_query": vectorQuery,
		"per_page":     perPage,
		"page":         page,
	}

	// Aplica filtros
	filterBy := t.buildFilterBy(filters)
	if filterBy != "" {
		searchBody["filter_by"] = filterBy
	}

	multiSearchBody := map[string]interface{}{
		"searches": []interface{}{searchBody},
	}

	return t.executeMultiSearch(ctx, multiSearchBody)
}

// MultiCollectionSearch executa busca em multiplas collections
func (t *TypesenseAdapter) MultiCollectionSearch(
	ctx context.Context,
	collections []string,
	query string,
	embedding []float32,
	config *v3.SearchConfig,
	searchType v3.SearchType,
	page, perPage int,
	filters map[string]interface{},
) (map[string]*SearchResult, error) {
	return t.MultiCollectionSearchWithAlternatives(ctx, collections, query, nil, embedding, config, searchType, page, perPage, filters)
}

// altSearch identifica uma busca alternativa do multi_search: a collection em que roda e a query.
type altSearch struct {
	collection string
	query      string
}

// MultiCollectionSearchWithAlternatives executa a busca em multiplas collections e soma a ela
// as buscas alternativas (a query reescrita com um sinônimo, por exemplo). A busca de query é a
// principal e define o resultado: os hits dela entram sempre, com os mesmos dados que teriam
// sem alternativas, e os hits das alternativas só acrescentam serviços que ela não achou
// (deduplicados pelo id; o hit da busca principal prevalece). Uma alternativa que falha é
// registrada no log e ignorada, porque ela só amplia a busca; a falha da principal continua
// sendo erro. As alternativas são buscas textuais, sem vector_query, e não se aplicam à busca
// semântica (q="*").
func (t *TypesenseAdapter) MultiCollectionSearchWithAlternatives(
	ctx context.Context,
	collections []string,
	query string,
	alternatives []string,
	embedding []float32,
	config *v3.SearchConfig,
	searchType v3.SearchType,
	page, perPage int,
	filters map[string]interface{},
) (map[string]*SearchResult, error) {
	searches := make([]interface{}, 0, len(collections))

	queryBy := strings.Join(config.QueryBy, ",")
	weights := make([]string, len(config.QueryWeights))
	for i, w := range config.QueryWeights {
		weights[i] = fmt.Sprintf("%d", w)
	}
	queryByWeights := strings.Join(weights, ",")

	// Formata embedding se disponivel
	var vectorQuery string
	if len(embedding) > 0 && (searchType == v3.SearchTypeSemantic || searchType == v3.SearchTypeHybrid || searchType == v3.SearchTypeAI) {
		embeddingStr := make([]string, len(embedding))
		for i, v := range embedding {
			embeddingStr[i] = fmt.Sprintf("%.6f", v)
		}
		alpha := config.Alpha
		if searchType == v3.SearchTypeSemantic {
			alpha = 1.0
		}
		vectorQuery = fmt.Sprintf("%s:([%s], alpha:%.2f)", config.EmbeddingField, strings.Join(embeddingStr, ","), alpha)
	}

	filterBy := t.buildFilterBy(filters)

	// buildSearch monta uma busca do lote. A busca vetorial só vai na principal: a alternativa é
	// textual e acrescenta os serviços que o sinônimo acha, não os vizinhos do embedding.
	buildSearch := func(coll, q string, withVector bool) map[string]interface{} {
		search := map[string]interface{}{
			"collection": coll,
			"per_page":   perPage,
			"page":       page,
		}

		if searchType == v3.SearchTypeSemantic {
			search["q"] = "*"
		} else {
			search["q"] = q
			search["query_by"] = queryBy
			search["query_by_weights"] = queryByWeights
			// Prioriza matches exatos no titulo e posicao dos tokens
			search["prioritize_exact_match"] = true
			search["prioritize_token_position"] = true
			// Tolerancia a erros de digitacao pedida (typos ou o padrao do modo). Sem este
			// parametro o Typesense aplica a tolerancia padrao dele (2) e typos=0 nao tem efeito.
			// A busca semantica (q="*") nao tem termo a tolerar e nao o leva.
			search["num_typos"] = numTyposParam(config.NumTypos)
		}

		if withVector && vectorQuery != "" {
			search["vector_query"] = vectorQuery
		}

		if filterBy != "" {
			search["filter_by"] = filterBy
		}

		return search
	}

	for _, coll := range collections {
		searches = append(searches, buildSearch(coll, query, true))
	}

	// As buscas alternativas vão depois das principais: as primeiras len(collections) respostas
	// são sempre as principais, na ordem de collections.
	var alts []altSearch
	if searchType != v3.SearchTypeSemantic {
		for _, alt := range alternatives {
			if alt == "" || alt == query {
				continue
			}
			for _, coll := range collections {
				alts = append(alts, altSearch{collection: coll, query: alt})
				searches = append(searches, buildSearch(coll, alt, false))
			}
		}
	}

	multiSearchBody := map[string]interface{}{
		"searches": searches,
	}

	// Executa multi_search
	jsonBody, err := json.Marshal(multiSearchBody)
	if err != nil {
		return nil, fmt.Errorf("erro ao serializar body: %w", err)
	}

	url := fmt.Sprintf("%s/multi_search", t.baseURL)
	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(jsonBody))
	if err != nil {
		return nil, fmt.Errorf("erro ao criar request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-TYPESENSE-API-KEY", t.apiKey)

	resp, err := t.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("erro ao executar request: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("erro ao ler resposta: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("busca falhou (status %d): %s", resp.StatusCode, string(body))
	}

	var multiResult struct {
		Results []api.MultiSearchResultItem `json:"results"`
	}
	if err := json.Unmarshal(body, &multiResult); err != nil {
		return nil, fmt.Errorf("erro ao parsear resposta: %w", err)
	}
	if len(multiResult.Results) != len(searches) {
		return nil, fmt.Errorf("resposta do multi_search com %d resultados para %d buscas", len(multiResult.Results), len(searches))
	}

	// Mapeia resultados por collection
	results := make(map[string]*SearchResult)
	var absent []*SearchError
	// Collections em que a busca principal já não achou nada por ausência da collection ou do
	// campo de filtro: as alternativas delas falhariam do mesmo jeito e ficam de fora.
	noAlternatives := make(map[string]bool)
	for i, coll := range collections {
		item := &multiResult.Results[i]
		if searchErr := multiSearchItemError(coll, item); searchErr != nil {
			if searchErr.Code == http.StatusNotFound {
				// Collection configurada que não existe no Typesense (404 "Not found." no resultado
				// da busca): fica de fora, com log, para não derrubar a busca das outras. Se nenhuma
				// collection responder, a busca falha logo abaixo.
				log.Printf("[Search v3] collection %s inexistente no Typesense (code %d: %s): fora desta busca", coll, searchErr.Code, searchErr.Message)
				absent = append(absent, searchErr)
				results[coll] = &SearchResult{Hits: []ranking.Hit{}}
				noAlternatives[coll] = true
				continue
			}
			if _, filtersSubcategory := filters["sub_categoria"]; filtersSubcategory && isMissingSubcategoryField(searchErr.Message) {
				// Collection sem o campo sub_categoria (schema v3 não aplicado): nenhum serviço está
				// indexado por subcategoria, então a busca é vazia, como nas rotas de subcategoria.
				log.Printf("[Search v3] campo sub_categoria ausente no schema de %s (schema v3 não aplicado?): respondendo lista vazia", coll)
				results[coll] = &SearchResult{Hits: []ranking.Hit{}}
				noAlternatives[coll] = true
				continue
			}
			return nil, searchErr
		}
		results[coll] = t.transformResult(&api.SearchResult{Found: item.Found, Hits: item.Hits})
		results[coll].HasMore = hasMorePages(item.Found, page, perPage)
	}

	// Nenhuma collection existe: não há serviço a dizer que não atende à busca, então é erro,
	// não lista vazia.
	if len(absent) > 0 && len(absent) == len(collections) {
		return nil, absent[0]
	}

	for i, alt := range alts {
		if noAlternatives[alt.collection] {
			continue
		}
		item := &multiResult.Results[len(collections)+i]
		if searchErr := multiSearchItemError(alt.collection, item); searchErr != nil {
			// A alternativa só amplia a busca: a falha dela não derruba o que a principal achou.
			log.Printf("[Search v3] busca alternativa %q em %s falhou (code %d: %s): ignorada", alt.query, alt.collection, searchErr.Code, searchErr.Message)
			continue
		}
		alternative := t.transformResult(&api.SearchResult{Found: item.Found, Hits: item.Hits})
		alternative.HasMore = hasMorePages(item.Found, page, perPage)
		mergeAlternativeHits(results[alt.collection], alternative)
	}

	return results, nil
}

// hasMorePages diz se o found de uma busca passa do que as páginas até a atual cobrem
// (found > page*perPage, escrito sem a multiplicação, que estoura com uma página enorme).
func hasMorePages(found *int, page, perPage int) bool {
	return found != nil && *found > 0 && perPage > 0 && (*found-1)/perPage >= page
}

// mergeAlternativeHits acrescenta ao resultado principal os hits da alternativa que ele ainda
// não tem. O total do resultado cresce com os serviços acrescentados, para nunca ficar abaixo do
// que a página mostra. Há mais páginas se a principal ou a alternativa têm.
func mergeAlternativeHits(main, alternative *SearchResult) {
	if main == nil || alternative == nil {
		return
	}
	main.HasMore = main.HasMore || alternative.HasMore

	seen := make(map[string]bool, len(main.Hits)+len(alternative.Hits))
	for _, hit := range main.Hits {
		if id := hitID(hit); id != "" {
			seen[id] = true
		}
	}

	for _, hit := range alternative.Hits {
		id := hitID(hit)
		if id == "" || seen[id] {
			continue
		}
		seen[id] = true
		main.Hits = append(main.Hits, hit)
		main.TotalFound++
	}
}

// hitID devolve o id do documento de um hit, ou "" se não tem.
func hitID(hit ranking.Hit) string {
	id, _ := hit.Document["id"].(string)
	return id
}

// numTyposParam formata num_typos para o Typesense, que aceita de 0 (exato) a 2. É texto,
// como o cliente oficial do Typesense o envia.
func numTyposParam(numTypos int) string {
	if numTypos < 0 {
		numTypos = 0
	}
	if numTypos > 2 {
		numTypos = 2
	}
	return strconv.Itoa(numTypos)
}

// multiSearchItemError devolve o erro de uma busca do multi_search, ou nil se ela deu certo.
func multiSearchItemError(collection string, item *api.MultiSearchResultItem) *SearchError {
	failed := item.Error != nil && *item.Error != ""
	if item.Code != nil && *item.Code >= http.StatusBadRequest {
		failed = true
	}
	if !failed {
		return nil
	}

	searchErr := &SearchError{Collection: collection}
	if item.Code != nil {
		searchErr.Code = int(*item.Code)
	}
	if item.Error != nil {
		searchErr.Message = *item.Error
	}
	return searchErr
}

// isMissingSubcategoryField diz se a mensagem do Typesense recusa o filtro porque o campo
// sub_categoria não existe no schema da collection.
func isMissingSubcategoryField(message string) bool {
	return strings.Contains(message, "Could not find a filter field named `sub_categoria`")
}

func (t *TypesenseAdapter) executeMultiSearch(ctx context.Context, body map[string]interface{}) (*SearchResult, error) {
	jsonBody, err := json.Marshal(body)
	if err != nil {
		return nil, fmt.Errorf("erro ao serializar body: %w", err)
	}

	url := fmt.Sprintf("%s/multi_search", t.baseURL)
	req, err := http.NewRequestWithContext(ctx, "POST", url, bytes.NewReader(jsonBody))
	if err != nil {
		return nil, fmt.Errorf("erro ao criar request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-TYPESENSE-API-KEY", t.apiKey)

	resp, err := t.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("erro ao executar request: %w", err)
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("erro ao ler resposta: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("busca falhou (status %d): %s", resp.StatusCode, string(respBody))
	}

	var multiResult struct {
		Results []api.SearchResult `json:"results"`
	}
	if err := json.Unmarshal(respBody, &multiResult); err != nil {
		return nil, fmt.Errorf("erro ao parsear resposta: %w", err)
	}

	if len(multiResult.Results) == 0 {
		return &SearchResult{Hits: []ranking.Hit{}, TotalFound: 0}, nil
	}

	return t.transformResult(&multiResult.Results[0]), nil
}

func (t *TypesenseAdapter) transformResult(result *api.SearchResult) *SearchResult {
	searchResult := &SearchResult{
		Hits: make([]ranking.Hit, 0),
	}

	if result.Found != nil {
		searchResult.TotalFound = *result.Found
	}

	if result.Hits == nil {
		return searchResult
	}

	for _, hit := range *result.Hits {
		if hit.Document == nil {
			continue
		}

		h := ranking.Hit{
			Document:       *hit.Document,
			TextMatch:      hit.TextMatch,
			VectorDistance: hit.VectorDistance,
		}
		searchResult.Hits = append(searchResult.Hits, h)
	}

	return searchResult
}

func (t *TypesenseAdapter) buildFilterBy(filters map[string]interface{}) string {
	if len(filters) == 0 {
		return ""
	}

	// Ordem estável: o mesmo conjunto de filtros gera sempre o mesmo filter_by.
	keys := make([]string, 0, len(filters))
	for key := range filters {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	parts := make([]string, 0, len(filters))
	for _, key := range keys {
		switch v := filters[key].(type) {
		case string:
			// Valores de texto vêm do cliente: ficam entre backticks, sem backticks
			// internos, para que não injetem expressões (ex.: "|| status:=0") no filtro.
			parts = append(parts, fmt.Sprintf("%s:=`%s`", key, strings.ReplaceAll(v, "`", "")))
		case int, int32, int64:
			parts = append(parts, fmt.Sprintf("%s:=%d", key, v))
		case bool:
			parts = append(parts, fmt.Sprintf("%s:=%t", key, v))
		}
	}

	return strings.Join(parts, " && ")
}

func strPtr(s string) *string { return &s }
func boolPtr(b bool) *bool    { return &b }

// GetDocument busca um documento por ID em uma collection especifica
func (t *TypesenseAdapter) GetDocument(ctx context.Context, collection, id string) (map[string]interface{}, error) {
	result, err := t.client.Collection(collection).Document(id).Retrieve(ctx)
	if err != nil {
		return nil, fmt.Errorf("documento nao encontrado: %w", err)
	}

	// Remove embedding do resultado para nao expor dados sensiveis
	delete(result, "embedding")

	return result, nil
}
