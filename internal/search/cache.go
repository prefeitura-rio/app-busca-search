package search

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"
	"sync"
	"time"

	v3 "github.com/prefeitura-rio/app-busca-search/internal/models/v3"
)

// SearchCache armazena resultados de busca em memória
type SearchCache struct {
	data    map[string]*CachedResult
	mu      sync.RWMutex
	ttl     time.Duration
	maxSize int
}

// CachedResult representa um resultado em cache
type CachedResult struct {
	Response  *v3.SearchResponse
	Timestamp time.Time
}

// NewSearchCache cria um novo cache de busca
func NewSearchCache(ttl time.Duration, maxSize int) *SearchCache {
	if ttl <= 0 {
		ttl = 2 * time.Minute
	}
	if maxSize <= 0 {
		maxSize = 500
	}
	return &SearchCache{
		data:    make(map[string]*CachedResult),
		ttl:     ttl,
		maxSize: maxSize,
	}
}

// Get busca um resultado no cache
func (c *SearchCache) Get(key string) *v3.SearchResponse {
	c.mu.RLock()
	defer c.mu.RUnlock()

	if cached, ok := c.data[key]; ok {
		if time.Since(cached.Timestamp) < c.ttl {
			return cached.Response
		}
	}
	return nil
}

// Set armazena um resultado no cache
func (c *SearchCache) Set(key string, response *v3.SearchResponse) {
	c.mu.Lock()
	defer c.mu.Unlock()

	// Limpa entradas expiradas se cache está cheio
	if len(c.data) >= c.maxSize {
		c.cleanup()
	}

	c.data[key] = &CachedResult{
		Response:  response,
		Timestamp: time.Now(),
	}
}

// GenerateKey gera uma chave única para a requisição.
//
// A chave cobre todo parâmetro que muda o resultado da busca: texto, tipo,
// paginação, collections, modo, alpha, threshold, expand, recency, typos e os
// filtros (category, sub_category, orgao, tempo_max, is_free e digital). Duas
// requisições que diferem em qualquer um deles não compartilham entrada de cache.
//
// A requisição precisa ter passado por Validate (o Engine.Search faz isso antes),
// porque expand, recency e typos entram pelo valor efetivo, que depende do modo:
// informar o que já é o padrão do modo reaproveita a entrada. O parâmetro fields
// fica de fora: o handler só recorta a resposta depois do cache.
func (c *SearchCache) GenerateKey(req *v3.SearchRequest) string {
	// Cada campo tem rótulo fixo e os textos entram com %q (escapados e entre aspas),
	// para que um valor vindo do cliente com "|" não passe por outra combinação de
	// parâmetros. Os números de ponto flutuante entram com precisão total: %.2f
	// juntaria alpha 0.301 e 0.304, que ordenam os resultados de modo diferente.
	keyData := fmt.Sprintf(
		"q=%q|type=%q|page=%d|per_page=%d|collections=%q|mode=%q|alpha=%s|threshold=%s|expand=%t|recency=%t|typos=%d|category=%q|sub_category=%q|orgao=%q|tempo_max=%q|is_free=%s|digital=%s",
		req.Query,
		req.Type,
		req.Page,
		req.PerPage,
		req.Collections,
		req.Mode,
		strconv.FormatFloat(req.Alpha, 'g', -1, 64),
		strconv.FormatFloat(req.Threshold, 'g', -1, 64),
		req.GetExpand(),
		req.GetRecency(),
		req.GetTypos(),
		req.Category,
		req.SubCategory,
		req.OrgaoGestor,
		req.TempoMax,
		triStateKey(req.IsFree),
		triStateKey(req.HasDigital),
	)

	hash := sha256.Sum256([]byte(keyData))
	return hex.EncodeToString(hash[:16])
}

// triStateKey distingue filtro ausente (nil), false e true: is_free=false e digital=false
// restringem o resultado, e a busca sem o parâmetro não.
func triStateKey(b *bool) string {
	switch {
	case b == nil:
		return "-"
	case *b:
		return "1"
	default:
		return "0"
	}
}

// cleanup remove entradas expiradas
func (c *SearchCache) cleanup() {
	now := time.Now()
	for key, cached := range c.data {
		if now.Sub(cached.Timestamp) > c.ttl {
			delete(c.data, key)
		}
	}

	// Se ainda está cheio, remove as mais antigas
	if len(c.data) >= c.maxSize {
		oldest := time.Now()
		oldestKey := ""
		for key, cached := range c.data {
			if cached.Timestamp.Before(oldest) {
				oldest = cached.Timestamp
				oldestKey = key
			}
		}
		if oldestKey != "" {
			delete(c.data, oldestKey)
		}
	}
}

// Clear limpa todo o cache
func (c *SearchCache) Clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.data = make(map[string]*CachedResult)
}

// Stats retorna estatísticas do cache
func (c *SearchCache) Stats() (size int, expired int) {
	c.mu.RLock()
	defer c.mu.RUnlock()

	size = len(c.data)
	now := time.Now()
	for _, cached := range c.data {
		if now.Sub(cached.Timestamp) > c.ttl {
			expired++
		}
	}
	return
}
