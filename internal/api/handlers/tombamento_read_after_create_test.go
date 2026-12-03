package handlers

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/prefeitura-rio/app-busca-search/internal/config"
	internalts "github.com/prefeitura-rio/app-busca-search/internal/typesense"
)

// Mensagem que o Typesense falso devolve nos erros: nunca pode chegar ao cliente da API.
const tombamentoFakeTypesenseLeak = "detalhe-interno-do-typesense"

// Tombamento cuja leitura por id no Typesense falso responde 503 (falha interna, não "não encontrado").
const tombamentoFailingID = "tomb-falha"

// tombamentoFakeTypesense imita um Typesense em várias réplicas atrás de um único endereço: o
// documento criado em tombamentos_overlay só aparece na leitura por id depois de staleReads
// leituras com 404, como numa seguidora que ainda não aplicou a escrita confirmada pelo líder.
type tombamentoFakeTypesense struct {
	mu         sync.Mutex
	staleReads int
	nextID     int
	docs       map[string]map[string]interface{}
	pending    map[string]int // leituras por id que ainda respondem 404, por documento
	reads      map[string]int // leituras por id recebidas, por documento
}

func newTombamentoFakeTypesense(t *testing.T, staleReads int) (*tombamentoFakeTypesense, *httptest.Server) {
	t.Helper()
	fake := &tombamentoFakeTypesense{
		staleReads: staleReads,
		docs:       map[string]map[string]interface{}{},
		pending:    map[string]int{},
		reads:      map[string]int{},
	}
	server := httptest.NewServer(http.HandlerFunc(fake.serve))
	t.Cleanup(server.Close)
	return fake, server
}

func (f *tombamentoFakeTypesense) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")

	switch {
	// Collections existem (verificação de schema na inicialização e antes de cada operação).
	case r.Method == http.MethodGet && len(parts) == 2 && parts[0] == "collections":
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"name": parts[1], "num_documents": 0, "fields": []interface{}{}})

	// Serviço novo do tombamento existe em prefrio_services_base.
	case r.Method == http.MethodGet && len(parts) == 4 && parts[1] == "prefrio_services_base" && parts[2] == "documents":
		_ = json.NewEncoder(w).Encode(map[string]interface{}{"id": parts[3], "nome_servico": "Servico Novo", "resumo": "resumo", "status": 1})

	// Busca de duplicata por serviço antigo: nenhum tombamento anterior.
	case r.Method == http.MethodGet && len(parts) == 4 && parts[1] == "tombamentos_overlay" && parts[3] == "search":
		_ = json.NewEncoder(w).Encode(map[string]interface{}{
			"found": 0, "out_of": 0, "page": 1, "search_time_ms": 0, "hits": []interface{}{},
			"request_params": map[string]interface{}{"collection_name": "tombamentos_overlay", "per_page": 1, "q": "*"},
		})

	// Criação: o líder confirma a escrita e devolve o documento com o id gerado.
	case r.Method == http.MethodPost && len(parts) == 3 && parts[1] == "tombamentos_overlay" && parts[2] == "documents":
		var doc map[string]interface{}
		if err := json.NewDecoder(r.Body).Decode(&doc); err != nil {
			http.Error(w, `{"message":"corpo inválido"}`, http.StatusBadRequest)
			return
		}
		f.nextID++
		id := fmt.Sprintf("%d", f.nextID)
		doc["id"] = id
		f.docs[id] = doc
		f.pending[id] = f.staleReads
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(doc)

	// Leitura por id: falha interna, documento ainda não replicado ou documento.
	case r.Method == http.MethodGet && len(parts) == 4 && parts[1] == "tombamentos_overlay" && parts[2] == "documents":
		id := parts[3]
		f.reads[id]++
		if id == tombamentoFailingID {
			http.Error(w, `{"message":"`+tombamentoFakeTypesenseLeak+`"}`, http.StatusServiceUnavailable)
			return
		}
		doc, ok := f.docs[id]
		if !ok || f.pending[id] > 0 {
			if ok {
				f.pending[id]--
			}
			http.Error(w, `{"message":"Could not find a document with id: `+id+` `+tombamentoFakeTypesenseLeak+`"}`, http.StatusNotFound)
			return
		}
		_ = json.NewEncoder(w).Encode(doc)

	default:
		http.Error(w, `{"message":"Not Found `+tombamentoFakeTypesenseLeak+`"}`, http.StatusNotFound)
	}
}

func (f *tombamentoFakeTypesense) readsOf(id string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reads[id]
}

// tombamentoRouter monta as rotas de tombamento como em routes.go, sem middleware, apontando para
// o Typesense falso.
func tombamentoRouter(t *testing.T, staleReads int) (*gin.Engine, *tombamentoFakeTypesense) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	fake, server := newTombamentoFakeTypesense(t, staleReads)
	u, err := url.Parse(server.URL)
	if err != nil {
		t.Fatalf("URL do Typesense falso: %v", err)
	}
	cfg := &config.Config{
		TypesenseProtocol: u.Scheme,
		TypesenseHost:     u.Hostname(),
		TypesensePort:     u.Port(),
		TypesenseAPIKey:   "test-key",
		GatewayBaseURL:    "https://gateway.test",
	}
	handler := NewTombamentoHandler(internalts.NewClient(cfg))

	r := gin.New()
	r.POST("/api/v1/admin/tombamentos", handler.CreateTombamento)
	r.GET("/api/v1/admin/tombamentos/:id", handler.GetTombamento)
	return r, fake
}

func createTombamento(t *testing.T, router *gin.Engine) string {
	t.Helper()
	body := `{"origem":"1746_v2_llm","id_servico_antigo":"antigo-1","id_servico_novo":"svc-novo"}`
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/v1/admin/tombamentos", strings.NewReader(body)))
	if w.Code != http.StatusCreated {
		t.Fatalf("POST status = %d, esperado 201; corpo: %s", w.Code, w.Body.String())
	}
	var created map[string]interface{}
	if err := json.Unmarshal(w.Body.Bytes(), &created); err != nil {
		t.Fatalf("corpo do POST não é JSON: %v; corpo: %s", err, w.Body.String())
	}
	id, _ := created["id"].(string)
	if id == "" {
		t.Fatalf("POST não devolveu id: %s", w.Body.String())
	}
	return id
}

// assertTombamentoError confere o status e a mensagem genérica, e que o corpo não leva o erro interno.
func assertTombamentoError(t *testing.T, w *httptest.ResponseRecorder, wantCode int, wantError string) {
	t.Helper()
	if w.Code != wantCode {
		t.Fatalf("status = %d, esperado %d; corpo: %s", w.Code, wantCode, w.Body.String())
	}
	var resp map[string]interface{}
	if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
		t.Fatalf("corpo não é JSON: %v; corpo: %s", err, w.Body.String())
	}
	if len(resp) != 1 || resp["error"] != wantError {
		t.Errorf("corpo = %s, esperado só {\"error\": %q}", w.Body.String(), wantError)
	}
	for _, leak := range []string{tombamentoFakeTypesenseLeak, "Could not find", "status:", "response:"} {
		if strings.Contains(w.Body.String(), leak) {
			t.Errorf("corpo vaza erro interno (%q): %s", leak, w.Body.String())
		}
	}
}

// GET /admin/tombamentos/:id logo após o POST que criou o tombamento responde 200, mesmo quando
// a réplica do Typesense que atende a leitura ainda não aplicou a escrita (DEV-951).
func TestGetTombamentoRightAfterCreateReadsYourWrites(t *testing.T) {
	router, fake := tombamentoRouter(t, 2)
	id := createTombamento(t, router)

	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/admin/tombamentos/"+id, nil))
	if w.Code != http.StatusOK {
		t.Fatalf("GET logo após o POST: status = %d, esperado 200; corpo: %s", w.Code, w.Body.String())
	}
	var got map[string]interface{}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatalf("corpo não é JSON: %v; corpo: %s", err, w.Body.String())
	}
	if got["id"] != id || got["id_servico_antigo"] != "antigo-1" || got["id_servico_novo"] != "svc-novo" {
		t.Errorf("tombamento lido = %s, esperado o recém-criado %s", w.Body.String(), id)
	}
	if reads := fake.readsOf(id); reads != 3 {
		t.Errorf("leituras por id = %d, esperado 3 (2 com 404 da réplica atrasada e 1 com o documento)", reads)
	}
}

// Tombamento que não existe continua 404 com mensagem genérica, depois de esgotar as releituras.
func TestGetTombamentoNotFoundStill404(t *testing.T) {
	router, fake := tombamentoRouter(t, 0)

	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/admin/tombamentos/nao-existe", nil))
	assertTombamentoError(t, w, http.StatusNotFound, "Tombamento não encontrado")
	if reads := fake.readsOf("nao-existe"); reads < 2 {
		t.Errorf("leituras por id = %d, esperado releitura do 404", reads)
	}
}

// Falha do Typesense na leitura não é "não encontrado": responde 500 genérico, sem reler.
func TestGetTombamentoTypesenseFailureIs500(t *testing.T) {
	router, fake := tombamentoRouter(t, 0)

	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/admin/tombamentos/"+tombamentoFailingID, nil))
	assertTombamentoError(t, w, http.StatusInternalServerError, "Erro ao buscar tombamento")
	if reads := fake.readsOf(tombamentoFailingID); reads != 1 {
		t.Errorf("leituras por id = %d, esperado 1 (falha interna não se relê)", reads)
	}
}
