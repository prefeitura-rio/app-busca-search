package handlers

import (
	"context"
	"errors"
	"log"
	"net/http"
	"strconv"

	"github.com/gin-gonic/gin"
	middlewares "github.com/prefeitura-rio/app-busca-search/internal/middleware"
	"github.com/prefeitura-rio/app-busca-search/internal/models"
	"github.com/prefeitura-rio/app-busca-search/internal/services"
	"github.com/prefeitura-rio/app-busca-search/internal/typesense"
)

type VersionHandler struct {
	typesenseClient *typesense.Client
}

func NewVersionHandler(client *typesense.Client) *VersionHandler {
	return &VersionHandler{
		typesenseClient: client,
	}
}

// ListServiceVersions godoc
// @Summary Lista todas as versões de um serviço
// @Description Retorna o histórico completo de versões de um serviço com paginação
// @Tags versions
// @Accept json
// @Produce json
// @Param id path string true "ID do serviço"
// @Param page query int false "Página" default(1)
// @Param per_page query int false "Resultados por página" default(10)
// @Success 200 {object} models.VersionHistory
// @Failure 400 {object} map[string]string
// @Failure 401 {object} map[string]string
// @Failure 404 {object} map[string]string
// @Failure 500 {object} map[string]string
// @Router /api/v1/admin/services/{id}/versions [get]
func (h *VersionHandler) ListServiceVersions(c *gin.Context) {
	serviceID := c.Param("id")
	if serviceID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "ID do serviço é obrigatório"})
		return
	}

	page, _ := strconv.Atoi(c.DefaultQuery("page", "1"))
	perPage, _ := strconv.Atoi(c.DefaultQuery("per_page", "10"))

	ctx := context.Background()
	history, err := h.typesenseClient.ListServiceVersions(ctx, serviceID, page, perPage)
	if err != nil {
		if errors.Is(err, typesense.ErrServiceNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"error": "Serviço não encontrado"})
			return
		}
		log.Printf("[ListServiceVersions] erro ao listar versões do serviço %s: %v", serviceID, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Erro ao listar versões"})
		return
	}

	// O CPF de quem editou nunca sai completo: só o nome serve para auditoria na interface.
	masked := *history
	masked.Versions = make([]models.ServiceVersion, len(history.Versions))
	for i, v := range history.Versions {
		masked.Versions[i] = v.WithMaskedCPF()
	}

	c.JSON(http.StatusOK, masked)
}

// GetServiceVersion godoc
// @Summary Busca uma versão específica de um serviço
// @Description Retorna os detalhes de uma versão específica
// @Tags versions
// @Accept json
// @Produce json
// @Param id path string true "ID do serviço"
// @Param version path int true "Número da versão"
// @Success 200 {object} models.ServiceVersion
// @Failure 400 {object} map[string]string
// @Failure 401 {object} map[string]string
// @Failure 404 {object} map[string]string
// @Failure 500 {object} map[string]string
// @Router /api/v1/admin/services/{id}/versions/{version} [get]
func (h *VersionHandler) GetServiceVersion(c *gin.Context) {
	serviceID := c.Param("id")
	if serviceID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "ID do serviço é obrigatório"})
		return
	}

	versionStr := c.Param("version")
	versionNum, err := strconv.ParseInt(versionStr, 10, 64)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Número da versão inválido"})
		return
	}

	ctx := context.Background()
	version, err := h.typesenseClient.GetServiceVersionByNumber(ctx, serviceID, versionNum)
	if err != nil {
		switch {
		case errors.Is(err, typesense.ErrServiceNotFound):
			c.JSON(http.StatusNotFound, gin.H{"error": "Serviço não encontrado"})
		case errors.Is(err, services.ErrVersionNotFound):
			c.JSON(http.StatusNotFound, gin.H{"error": "Versão não encontrada"})
		default:
			log.Printf("[GetServiceVersion] erro ao buscar versão %d do serviço %s: %v", versionNum, serviceID, err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Erro ao buscar versão"})
		}
		return
	}

	c.JSON(http.StatusOK, version.WithMaskedCPF())
}

// CompareServiceVersions godoc
// @Summary Compara duas versões de um serviço
// @Description Retorna as diferenças entre duas versões
// @Tags versions
// @Accept json
// @Produce json
// @Param id path string true "ID do serviço"
// @Param from_version query int true "Versão de origem"
// @Param to_version query int true "Versão de destino"
// @Success 200 {object} models.VersionDiff
// @Failure 400 {object} map[string]string
// @Failure 401 {object} map[string]string
// @Failure 404 {object} map[string]string
// @Failure 500 {object} map[string]string
// @Router /api/v1/admin/services/{id}/versions/compare [get]
func (h *VersionHandler) CompareServiceVersions(c *gin.Context) {
	serviceID := c.Param("id")
	if serviceID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "ID do serviço é obrigatório"})
		return
	}

	fromVersionStr := c.Query("from_version")
	toVersionStr := c.Query("to_version")

	if fromVersionStr == "" || toVersionStr == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "from_version e to_version são obrigatórios"})
		return
	}

	fromVersion, err := strconv.ParseInt(fromVersionStr, 10, 64)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "from_version inválido"})
		return
	}

	toVersion, err := strconv.ParseInt(toVersionStr, 10, 64)
	if err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "to_version inválido"})
		return
	}

	ctx := context.Background()
	diff, err := h.typesenseClient.CompareServiceVersions(ctx, serviceID, fromVersion, toVersion)
	if err != nil {
		switch {
		case errors.Is(err, typesense.ErrServiceNotFound):
			c.JSON(http.StatusNotFound, gin.H{"error": "Serviço não encontrado"})
		case errors.Is(err, services.ErrVersionNotFound):
			c.JSON(http.StatusNotFound, gin.H{"error": "Versão não encontrada"})
		default:
			log.Printf("[CompareServiceVersions] erro ao comparar versões do serviço %s: %v", serviceID, err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Erro ao comparar versões"})
		}
		return
	}

	c.JSON(http.StatusOK, diff)
}

// RollbackService godoc
// @Summary Realiza rollback de um serviço para uma versão anterior
// @Description Cria uma nova versão que restaura o conteúdo de uma versão anterior (git-revert style), marcada com is_rollback, rollback_to_version e change_type "rollback". slug, slug_history e created_at do serviço são preservados.
// @Tags versions
// @Accept json
// @Produce json
// @Param id path string true "ID do serviço"
// @Param rollback body models.RollbackRequest true "Dados do rollback"
// @Success 200 {object} models.PrefRioService
// @Failure 400 {object} map[string]string
// @Failure 401 {object} map[string]string
// @Failure 404 {object} map[string]string
// @Failure 500 {object} map[string]string
// @Router /api/v1/admin/services/{id}/rollback [post]
func (h *VersionHandler) RollbackService(c *gin.Context) {
	serviceID := c.Param("id")
	if serviceID == "" {
		c.JSON(http.StatusBadRequest, gin.H{"error": "ID do serviço é obrigatório"})
		return
	}

	var request models.RollbackRequest
	if err := c.ShouldBindJSON(&request); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "Dados inválidos: " + err.Error()})
		return
	}

	ctx := context.Background()

	// Busca a versão alvo do rollback
	targetVersion, err := h.typesenseClient.GetServiceVersionByNumber(ctx, serviceID, request.ToVersion)
	if err != nil {
		switch {
		case errors.Is(err, typesense.ErrServiceNotFound):
			c.JSON(http.StatusNotFound, gin.H{"error": "Serviço não encontrado"})
		case errors.Is(err, services.ErrVersionNotFound):
			c.JSON(http.StatusNotFound, gin.H{"error": "Versão alvo não encontrada"})
		default:
			log.Printf("[RollbackService] erro ao buscar versão alvo %d do serviço %s: %v", request.ToVersion, serviceID, err)
			c.JSON(http.StatusInternalServerError, gin.H{"error": "Erro ao buscar versão alvo"})
		}
		return
	}

	// Busca a versão atual para diff
	currentVersion, err := h.typesenseClient.GetLatestServiceVersion(ctx, serviceID)
	if err != nil {
		log.Printf("[RollbackService] erro ao buscar versão atual do serviço %s: %v", serviceID, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Erro ao buscar versão atual"})
		return
	}

	// Parte do serviço atual: o que não está no snapshot da versão (slug, slug_history,
	// created_at, buttons, agents, extra_fields, sub_categoria) não é desfeito pelo rollback.
	existingService, err := h.typesenseClient.GetPrefRioService(ctx, serviceID)
	if err != nil {
		if errors.Is(err, typesense.ErrServiceNotFound) {
			c.JSON(http.StatusNotFound, gin.H{"error": "Serviço não encontrado"})
			return
		}
		log.Printf("[RollbackService] erro ao buscar o serviço %s: %v", serviceID, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Erro ao buscar serviço"})
		return
	}

	rolledBackService := applyVersionContent(existingService, targetVersion)

	changeReason := request.ChangeReason
	if changeReason == "" {
		changeReason = "Rollback para versão " + strconv.FormatInt(request.ToVersion, 10)
	}

	updatedService, err := h.typesenseClient.RollbackPrefRioServiceWithVersion(
		ctx,
		serviceID,
		rolledBackService,
		middlewares.GetUserName(c),
		middlewares.GetUserCPF(c),
		changeReason,
		targetVersion.VersionNumber,
	)
	if err != nil {
		log.Printf("[RollbackService] erro ao realizar rollback do serviço %s para a versão %d: %v", serviceID, request.ToVersion, err)
		c.JSON(http.StatusInternalServerError, gin.H{"error": "Erro ao realizar rollback"})
		return
	}

	c.JSON(http.StatusOK, gin.H{
		"message":          "Rollback realizado com sucesso",
		"rolled_back_to":   request.ToVersion,
		"previous_version": currentVersion.VersionNumber,
		"service":          updatedService,
	})
}

// applyVersionContent devolve uma cópia de current com os campos de conteúdo do snapshot version.
func applyVersionContent(current *models.PrefRioService, version *models.ServiceVersion) *models.PrefRioService {
	restored := *current
	restored.NomeServico = version.NomeServico
	restored.OrgaoGestor = version.OrgaoGestor
	restored.Resumo = version.Resumo
	restored.TempoAtendimento = version.TempoAtendimento
	restored.CustoServico = version.CustoServico
	restored.ResultadoSolicitacao = version.ResultadoSolicitacao
	restored.DescricaoCompleta = version.DescricaoCompleta
	restored.Autor = version.Autor
	restored.DocumentosNecessarios = version.DocumentosNecessarios
	restored.InstrucoesSolicitante = version.InstrucoesSolicitante
	restored.CanaisDigitais = version.CanaisDigitais
	restored.CanaisPresenciais = version.CanaisPresenciais
	restored.ServicoNaoCobre = version.ServicoNaoCobre
	restored.LegislacaoRelacionada = version.LegislacaoRelacionada
	restored.TemaGeral = version.TemaGeral
	restored.PublicoEspecifico = version.PublicoEspecifico
	restored.FixarDestaque = version.FixarDestaque
	restored.AwaitingApproval = version.AwaitingApproval
	restored.PublishedAt = version.PublishedAt
	restored.IsFree = version.IsFree
	restored.Status = version.Status
	restored.SearchContent = version.SearchContent
	return &restored
}
