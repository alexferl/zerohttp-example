package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	zh "github.com/alexferl/zerohttp"
	"github.com/alexferl/zerohttp/openapi"
	"github.com/alexferl/zerohttp/zhtest"

	"github.com/alexferl/zerohttp-example/handlers"
)

func TestSetupOpenAPI(t *testing.T) {
	server := zh.New()
	h := &handlers.Handler{}

	server.GET("/records", openapi.Handler(openapi.Endpoint{OperationID: "listRecords"}, h.ListRecords))
	server.GET("/records/{id}", openapi.Handler(openapi.Endpoint{OperationID: "getRecord"}, h.GetRecord))
	server.GET("/inventory", openapi.Handler(openapi.Endpoint{OperationID: "listInventory"}, h.ListInventory))

	setupOpenAPI(server)

	req := httptest.NewRequest(http.MethodGet, "/openapi.json", nil)
	w := httptest.NewRecorder()
	server.ServeHTTP(w, req)

	zhtest.AssertWith(t, w).Status(http.StatusOK)
	zhtest.AssertWith(t, w).Header("Content-Type", "application/openapi+json; charset=utf-8")

	var doc openapi.Document
	zhtest.AssertNoError(t, json.Unmarshal(w.Body.Bytes(), &doc))
	zhtest.AssertEqual(t, openapi.Version, doc.OpenAPI)
	zhtest.AssertNotNil(t, doc.Paths["/records"])
	zhtest.AssertNotNil(t, doc.Paths["/records/{id}"])
	zhtest.AssertNotNil(t, doc.Paths["/inventory"])
}
