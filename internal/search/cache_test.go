package search

import (
	"errors"
	"testing"
	"time"

	v3 "github.com/prefeitura-rio/app-busca-search/internal/models/v3"
)

func boolPtr(b bool) *bool { return &b }
func intPtr(i int) *int    { return &i }

// newCacheRequest monta uma requisição já validada, como o Engine.Search a entrega
// ao cache (Validate roda antes de GenerateKey), e aplica a mudança do teste.
func newCacheRequest(t *testing.T, mutate func(*v3.SearchRequest)) *v3.SearchRequest {
	t.Helper()
	req := &v3.SearchRequest{
		Query: "certidão",
		Type:  v3.SearchTypeKeyword,
	}
	if mutate != nil {
		mutate(req)
	}
	// Validate recusa tempo_max e digital (DEV-1055: sem campo indexado, a busca responde 400
	// antes do cache), mas só depois de aplicar os padrões. A chave continua distinguindo os
	// dois filtros, para o cache nunca misturar buscas se um dia eles voltarem a ser aceitos.
	if err := req.Validate(); err != nil && !errors.Is(err, v3.ErrFilterNotSupported) {
		t.Fatalf("Validate: %v", err)
	}
	return req
}

// DEV-1054: todo parâmetro que muda o resultado da busca precisa mudar a chave, senão
// duas buscas diferentes compartilham a resposta guardada pelo TTL do cache.
func TestGenerateKey_CadaParametroQueMudaOResultadoMudaAChave(t *testing.T) {
	cache := NewSearchCache(time.Minute, 10)

	base := cache.GenerateKey(newCacheRequest(t, nil))

	mutations := []struct {
		name   string
		mutate func(*v3.SearchRequest)
	}{
		{"q", func(r *v3.SearchRequest) { r.Query = "iptu" }},
		{"type", func(r *v3.SearchRequest) { r.Type = v3.SearchTypeHybrid }},
		{"page", func(r *v3.SearchRequest) { r.Page = 2 }},
		{"per_page", func(r *v3.SearchRequest) { r.PerPage = 22 }},
		{"collections", func(r *v3.SearchRequest) { r.Collections = "prefrio_services_base" }},
		{"mode", func(r *v3.SearchRequest) { r.Mode = v3.SearchModeAgent }},
		{"alpha", func(r *v3.SearchRequest) { r.Alpha = 0.8 }},
		{"alpha com diferença abaixo de 0,01", func(r *v3.SearchRequest) { r.Alpha = 0.301 }},
		{"threshold", func(r *v3.SearchRequest) { r.Threshold = 0.4 }},
		{"expand=false (padrão do modo human é true)", func(r *v3.SearchRequest) { r.Expand = boolPtr(false) }},
		{"recency=false (padrão do modo human é true)", func(r *v3.SearchRequest) { r.Recency = boolPtr(false) }},
		{"typos=0 (padrão do modo human é 2)", func(r *v3.SearchRequest) { r.Typos = intPtr(0) }},
		{"typos=1 (padrão do modo human é 2)", func(r *v3.SearchRequest) { r.Typos = intPtr(1) }},
		{"category", func(r *v3.SearchRequest) { r.Category = "documentos" }},
		{"sub_category", func(r *v3.SearchRequest) { r.SubCategory = "certidoes" }},
		{"orgao", func(r *v3.SearchRequest) { r.OrgaoGestor = "1400" }},
		{"tempo_max", func(r *v3.SearchRequest) { r.TempoMax = "imediato" }},
		{"is_free=true", func(r *v3.SearchRequest) { r.IsFree = boolPtr(true) }},
		{"is_free=false", func(r *v3.SearchRequest) { r.IsFree = boolPtr(false) }},
		{"digital=true", func(r *v3.SearchRequest) { r.HasDigital = boolPtr(true) }},
		{"digital=false", func(r *v3.SearchRequest) { r.HasDigital = boolPtr(false) }},
	}

	seen := map[string]string{"(base)": base}
	for _, m := range mutations {
		key := cache.GenerateKey(newCacheRequest(t, m.mutate))
		for name, other := range seen {
			if key == other {
				t.Errorf("a chave de %q é igual à de %q (%s): as duas buscas compartilhariam o cache", m.name, name, key)
			}
		}
		seen[m.name] = key
	}
}

// Cada filtro sozinho, na mesma busca (mesmos q, type, page e per_page), tem chave
// própria: é a sequência A–D da issue, em que só o orgao muda.
func TestGenerateKey_FiltroSozinhoNaoCompartilhaChaveComBuscaSemFiltro(t *testing.T) {
	cache := NewSearchCache(time.Minute, 10)

	withoutFilter := cache.GenerateKey(newCacheRequest(t, func(r *v3.SearchRequest) { r.PerPage = 21 }))
	withOrgao := cache.GenerateKey(newCacheRequest(t, func(r *v3.SearchRequest) {
		r.PerPage = 21
		r.OrgaoGestor = "1400"
	}))

	if withoutFilter == withOrgao {
		t.Fatalf("busca com orgao=1400 e sem filtro têm a mesma chave: %s", withoutFilter)
	}
}

// expand, recency e typos entram pelo valor efetivo: informar o que já é o padrão do
// modo reaproveita a entrada, em vez de gerar uma chave por ponteiro (o `%v` de um
// *bool imprime o endereço, e quem informava expand ou recency nunca acertava o cache).
func TestGenerateKey_ExpandRecencyTyposPeloValorEfetivo(t *testing.T) {
	cache := NewSearchCache(time.Minute, 10)

	tests := []struct {
		name string
		a, b func(*v3.SearchRequest)
		same bool
	}{
		{
			name: "human: expand=true informado equivale ao padrão",
			a:    func(r *v3.SearchRequest) {},
			b:    func(r *v3.SearchRequest) { r.Expand = boolPtr(true) },
			same: true,
		},
		{
			name: "human: recency=true informado equivale ao padrão",
			a:    func(r *v3.SearchRequest) {},
			b:    func(r *v3.SearchRequest) { r.Recency = boolPtr(true) },
			same: true,
		},
		{
			name: "human: typos=2 informado equivale ao padrão",
			a:    func(r *v3.SearchRequest) {},
			b:    func(r *v3.SearchRequest) { r.Typos = intPtr(2) },
			same: true,
		},
		{
			name: "typos acima de 2 vale 2 (GetTypos limita)",
			a:    func(r *v3.SearchRequest) { r.Typos = intPtr(2) },
			b:    func(r *v3.SearchRequest) { r.Typos = intPtr(9) },
			same: true,
		},
		{
			name: "typos abaixo de 0 vale 0 (GetTypos limita)",
			a:    func(r *v3.SearchRequest) { r.Typos = intPtr(0) },
			b:    func(r *v3.SearchRequest) { r.Typos = intPtr(-3) },
			same: true,
		},
		{
			name: "agent: expand=false informado equivale ao padrão",
			a:    func(r *v3.SearchRequest) { r.Mode = v3.SearchModeAgent },
			b: func(r *v3.SearchRequest) {
				r.Mode = v3.SearchModeAgent
				r.Expand = boolPtr(false)
			},
			same: true,
		},
		{
			name: "agent: recency=false informado equivale ao padrão",
			a:    func(r *v3.SearchRequest) { r.Mode = v3.SearchModeAgent },
			b: func(r *v3.SearchRequest) {
				r.Mode = v3.SearchModeAgent
				r.Recency = boolPtr(false)
			},
			same: true,
		},
		{
			name: "agent: typos=1 informado equivale ao padrão",
			a:    func(r *v3.SearchRequest) { r.Mode = v3.SearchModeAgent },
			b: func(r *v3.SearchRequest) {
				r.Mode = v3.SearchModeAgent
				r.Typos = intPtr(1)
			},
			same: true,
		},
		{
			name: "agent: expand=true muda o resultado e a chave",
			a:    func(r *v3.SearchRequest) { r.Mode = v3.SearchModeAgent },
			b: func(r *v3.SearchRequest) {
				r.Mode = v3.SearchModeAgent
				r.Expand = boolPtr(true)
			},
			same: false,
		},
		{
			name: "ponteiros diferentes com o mesmo valor compartilham a chave",
			a:    func(r *v3.SearchRequest) { r.Expand = boolPtr(false); r.Recency = boolPtr(false); r.Typos = intPtr(0) },
			b:    func(r *v3.SearchRequest) { r.Expand = boolPtr(false); r.Recency = boolPtr(false); r.Typos = intPtr(0) },
			same: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			keyA := cache.GenerateKey(newCacheRequest(t, tt.a))
			keyB := cache.GenerateKey(newCacheRequest(t, tt.b))
			if (keyA == keyB) != tt.same {
				t.Errorf("chaves iguais = %v, esperado %v (%s e %s)", keyA == keyB, tt.same, keyA, keyB)
			}
		})
	}
}

// A mesma busca repetida sem mudança continua com a mesma chave (e vem do cache).
func TestGenerateKey_MesmaBuscaRepetidaTemAMesmaChave(t *testing.T) {
	cache := NewSearchCache(time.Minute, 10)

	build := func() *v3.SearchRequest {
		return newCacheRequest(t, func(r *v3.SearchRequest) {
			r.Collections = "prefrio_services_base,1746"
			r.Mode = v3.SearchModeAgent
			r.Alpha = 0.7
			r.Threshold = 0.25
			r.Expand = boolPtr(true)
			r.Recency = boolPtr(true)
			r.Typos = intPtr(0)
			r.Category = "documentos"
			r.SubCategory = "certidoes"
			r.OrgaoGestor = "1400"
			r.TempoMax = "imediato"
			r.IsFree = boolPtr(true)
			r.HasDigital = boolPtr(false)
		})
	}

	if a, b := cache.GenerateKey(build()), cache.GenerateKey(build()); a != b {
		t.Errorf("a mesma busca gerou chaves diferentes: %s e %s", a, b)
	}
}

// fields só recorta a resposta no handler, depois do cache: não entra na chave.
func TestGenerateKey_FieldsNaoMudaAChave(t *testing.T) {
	cache := NewSearchCache(time.Minute, 10)

	plain := cache.GenerateKey(newCacheRequest(t, nil))
	withFields := cache.GenerateKey(newCacheRequest(t, func(r *v3.SearchRequest) {
		r.Fields = "title,score"
		r.ParseFields()
	}))

	if plain != withFields {
		t.Errorf("fields mudou a chave: %s e %s", plain, withFields)
	}
}

// Os campos de texto vêm do cliente: um valor com o separador não pode se passar por
// outra combinação de parâmetros.
func TestGenerateKey_ValorComSeparadorNaoColideComOutraCombinacao(t *testing.T) {
	cache := NewSearchCache(time.Minute, 10)

	tests := []struct {
		name string
		a, b func(*v3.SearchRequest)
	}{
		{
			name: "category com | contra category e sub_category",
			a:    func(r *v3.SearchRequest) { r.Category = "a|b" },
			b: func(r *v3.SearchRequest) {
				r.Category = "a"
				r.SubCategory = "b"
			},
		},
		{
			name: "sub_category com | contra sub_category e orgao",
			a:    func(r *v3.SearchRequest) { r.SubCategory = "a|b" },
			b: func(r *v3.SearchRequest) {
				r.SubCategory = "a"
				r.OrgaoGestor = "b"
			},
		},
		{
			name: "orgao com | contra orgao e tempo_max",
			a:    func(r *v3.SearchRequest) { r.OrgaoGestor = "a|b" },
			b: func(r *v3.SearchRequest) {
				r.OrgaoGestor = "a"
				r.TempoMax = "b"
			},
		},
		{
			name: "q com | contra q e collections",
			a:    func(r *v3.SearchRequest) { r.Query = "a|b" },
			b: func(r *v3.SearchRequest) {
				r.Query = "a"
				r.Collections = "b"
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			keyA := cache.GenerateKey(newCacheRequest(t, tt.a))
			keyB := cache.GenerateKey(newCacheRequest(t, tt.b))
			if keyA == keyB {
				t.Errorf("combinações diferentes geraram a mesma chave: %s", keyA)
			}
		})
	}
}

// A resposta guardada para uma busca só é devolvida para a mesma chave.
func TestSearchCache_RespostaSoVoltaParaAMesmaBusca(t *testing.T) {
	cache := NewSearchCache(time.Minute, 10)

	withOrgao := newCacheRequest(t, func(r *v3.SearchRequest) { r.OrgaoGestor = "1400" })
	withoutFilter := newCacheRequest(t, nil)

	stored := &v3.SearchResponse{Pagination: v3.NewPagination(1, 10, 1)}
	cache.Set(cache.GenerateKey(withOrgao), stored)

	if got := cache.Get(cache.GenerateKey(withOrgao)); got != stored {
		t.Errorf("a busca com orgao não recebeu a própria resposta do cache: %v", got)
	}
	if got := cache.Get(cache.GenerateKey(withoutFilter)); got != nil {
		t.Errorf("a busca sem filtro recebeu a resposta da busca com orgao: %v", got)
	}
}
