package v3

import (
	"fmt"
	"net/url"
	"reflect"
	"strings"
)

// SearchRequest representa uma requisição de busca v3
// @Description Parâmetros de requisição para busca unificada v3.
type SearchRequest struct {
	// Query de busca (obrigatório). Termos a serem pesquisados.
	Query string `form:"q" binding:"required" example:"certidão de nascimento"`
	// Tipo de busca: keyword, semantic, hybrid, ai (obrigatório)
	Type SearchType `form:"type" binding:"required" example:"hybrid" enums:"keyword,semantic,hybrid,ai"`

	// Página de resultados (default: 1, mínimo: 1)
	Page int `form:"page" example:"1" minimum:"1"`
	// Resultados por página (default: 10, máximo: 100)
	PerPage int `form:"per_page" example:"10" minimum:"1" maximum:"100"`

	// Collections para buscar (comma-separated). Se vazio, busca em todas.
	Collections string `form:"collections" example:"prefrio_services_base,1746"`

	// Modo de resposta: human (completo) ou agent (compacto para chatbots)
	Mode SearchMode `form:"mode" example:"human" enums:"human,agent"`

	// Peso do score textual (0-1). Alpha=1 é 100% texto, Alpha=0 é 100% vetor. Default: 0.5
	Alpha float64 `form:"alpha" example:"0.5" minimum:"0" maximum:"1"`

	// Score mínimo para incluir resultado (0-1). Resultados abaixo são filtrados antes de paginar:
	// pagination.total e total_pages contam só os que passaram. Fora de 0 a 1, a busca responde 400.
	Threshold float64 `form:"threshold" example:"0.3" minimum:"0" maximum:"1"`

	// Expandir query com sinônimos. Default: true (human), false (agent)
	Expand *bool `form:"expand" example:"true"`
	// Aplicar boost de recência. Default: true (human), false (agent)
	Recency *bool `form:"recency" example:"true"`
	// Tolerância a typos: 0=exato, 1=pouco, 2=muito. Default: 2 (human), 1 (agent)
	Typos *int `form:"typos" example:"2" minimum:"0" maximum:"2"`

	// Filtrar por categoria (tema_geral)
	Category string `form:"category" example:"documentos"`
	// Filtrar por subcategoria
	SubCategory string `form:"sub_category" example:"certidoes"`
	// Filtrar por órgão gestor
	OrgaoGestor string `form:"orgao" example:"SMDC"`
	// Não suportado: o schema não tem campo indexado de faixa de prazo. Quando informado,
	// Validate responde ErrFilterNotSupported (400) em vez de uma lista vazia.
	TempoMax string `form:"tempo_max" swaggerignore:"true"`
	// Filtrar apenas serviços gratuitos (true) ou pagos (false)
	IsFree *bool `form:"is_free" example:"true"`
	// Não suportado: o schema não tem campo indexado de canal digital. Quando informado,
	// Validate responde ErrFilterNotSupported (400) em vez de uma lista vazia.
	HasDigital *bool `form:"digital" swaggerignore:"true"`

	// Campos a retornar (comma-separated). Reduz payload da resposta.
	// Valores: id,collection,type,title,description,category,slug,url,score,data,buttons
	Fields string `form:"fields" example:"title,description,score,buttons"`

	// Interno (preenchido pelo handler, não exposto na API)
	ParsedCollections []string `form:"-" json:"-" swaggerignore:"true"`
	ParsedFields      []string `form:"-" json:"-" swaggerignore:"true"`
}

// optionalQueryParams são os parâmetros opcionais da requisição: os campos ponteiro, em que
// nil significa "não informado" e o padrão vem do modo (ou de nenhum filtro). Calculado dos
// campos para que um ponteiro novo entre na lista sozinho.
var optionalQueryParams = func() []string {
	var names []string
	t := reflect.TypeOf(SearchRequest{})
	for i := 0; i < t.NumField(); i++ {
		field := t.Field(i)
		name, _, _ := strings.Cut(field.Tag.Get("form"), ",")
		if field.Type.Kind() == reflect.Ptr && name != "" && name != "-" {
			names = append(names, name)
		}
	}
	return names
}()

// OptionalQueryParams lista os parâmetros opcionais da busca (expand, recency, typos, is_free
// e digital): os campos ponteiro de SearchRequest.
func OptionalQueryParams() []string {
	return append([]string(nil), optionalQueryParams...)
}

// WithoutEmptyOptionalParams devolve uma cópia da query string sem os valores vazios dos
// parâmetros opcionais: informar o parâmetro sem valor (is_free=) equivale a não informá-lo.
// O binding do gin lê o valor vazio de um *bool como false (e o de um *int como 0), o que
// transformava is_free= em "só os pagos", expand= e recency= em false e typos= em busca
// exata. Valores não vazios, ainda que inválidos, seguem para o binding, que os recusa.
func WithoutEmptyOptionalParams(values url.Values) url.Values {
	cleaned := make(url.Values, len(values))
	for key, vs := range values {
		cleaned[key] = append([]string(nil), vs...)
	}
	for _, name := range optionalQueryParams {
		vs, ok := cleaned[name]
		if !ok {
			continue
		}
		kept := vs[:0]
		for _, v := range vs {
			if v != "" {
				kept = append(kept, v)
			}
		}
		if len(kept) == 0 {
			delete(cleaned, name)
			continue
		}
		cleaned[name] = kept
	}
	return cleaned
}

// Validate valida e aplica defaults à requisição
func (r *SearchRequest) Validate() error {
	if r.Query == "" {
		return ErrQueryRequired
	}

	if !r.Type.IsValid() {
		return ErrInvalidSearchType
	}

	// Defaults de paginação
	if r.Page < 1 {
		r.Page = 1
	}
	if r.PerPage < 1 {
		r.PerPage = 10
	}
	if r.PerPage > 100 {
		r.PerPage = 100
	}

	// Default de modo
	if r.Mode == "" {
		r.Mode = SearchModeHuman
	}
	if !r.Mode.IsValid() {
		r.Mode = SearchModeHuman
	}

	// Default de alpha
	if r.Alpha <= 0 || r.Alpha > 1 {
		r.Alpha = 0.3
	}

	// O threshold é um score mínimo de 0 a 1. A comparação nega o intervalo válido para
	// recusar também NaN, que não é menor nem maior que nada.
	if !(r.Threshold >= 0 && r.Threshold <= 1) {
		return ErrInvalidThreshold
	}

	// Recusa os filtros sem campo indexado depois de aplicar os padrões: a requisição sai
	// normalizada mesmo quando é recusada.
	if unsupported := r.unsupportedFilters(); len(unsupported) > 0 {
		return fmt.Errorf("%w: %s", ErrFilterNotSupported, strings.Join(unsupported, ", "))
	}

	return nil
}

// unsupportedFilters lista os filtros informados que a busca não consegue aplicar porque o
// schema da collection não tem campo indexado para eles (tempo_max e digital).
func (r *SearchRequest) unsupportedFilters() []string {
	var names []string
	if r.TempoMax != "" {
		names = append(names, "tempo_max")
	}
	if r.HasDigital != nil {
		names = append(names, "digital")
	}
	return names
}

// GetExpand retorna se query expansion está habilitado
func (r *SearchRequest) GetExpand() bool {
	if r.Expand != nil {
		return *r.Expand
	}
	return r.Mode == SearchModeHuman
}

// GetRecency retorna se recency boost está habilitado
func (r *SearchRequest) GetRecency() bool {
	if r.Recency != nil {
		return *r.Recency
	}
	return r.Mode == SearchModeHuman
}

// GetTypos retorna tolerância a typos
func (r *SearchRequest) GetTypos() int {
	if r.Typos != nil {
		if *r.Typos < 0 {
			return 0
		}
		if *r.Typos > 2 {
			return 2
		}
		return *r.Typos
	}
	if r.Mode == SearchModeAgent {
		return 1
	}
	return 2
}

// ParseFields parsea o parâmetro fields em uma lista
func (r *SearchRequest) ParseFields() {
	if r.Fields == "" {
		r.ParsedFields = nil
		return
	}
	parts := strings.Split(r.Fields, ",")
	r.ParsedFields = make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p != "" {
			r.ParsedFields = append(r.ParsedFields, p)
		}
	}
}

// HasField verifica se um campo específico foi solicitado
func (r *SearchRequest) HasField(field string) bool {
	if len(r.ParsedFields) == 0 {
		return true // Se não especificou, retorna todos
	}
	for _, f := range r.ParsedFields {
		if f == field {
			return true
		}
	}
	return false
}
