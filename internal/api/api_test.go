package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/parcelry/inventory/internal/auth"
	"github.com/parcelry/inventory/internal/reservation"
	"github.com/parcelry/inventory/internal/store"
)

const (
	jwtSecret     = "test-jwt-secret"
	serviceSecret = "test-service-secret"
	legacyToken   = "test-legacy-token"

	custA = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	custB = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	order = "cccccccc-cccc-4ccc-8ccc-cccccccccccc"
	resID = "dddddddd-dddd-4ddd-8ddd-dddddddddddd"
)

// fakeStore records the arguments handlers pass down and returns canned data.
type fakeStore struct {
	pingErr error

	stockFilter   store.StockFilter
	skuCustomer   string
	resFilter     store.ReservationFilter
	receiptInput  store.ReceiptInput
	receiptErr    error
	adjustErr     error
	reserveInput  store.ReserveInput
	reserveErr    error
	reserveExists bool
	releaseErr    error
	released      string
	reorderPoint  int
	availSKUs     []string
}

func (f *fakeStore) Ping(context.Context) error { return f.pingErr }
func (f *fakeStore) ListWarehouses(context.Context) ([]store.Warehouse, error) {
	return []store.Warehouse{{Code: "AMS1", Active: true}, {Code: "LEJ1", Active: true}}, nil
}
func (f *fakeStore) ListSKUs(_ context.Context, customerID string, _ store.Page) ([]store.SKU, int, error) {
	f.skuCustomer = customerID
	return nil, 0, nil
}
func (f *fakeStore) GetSKU(_ context.Context, customerID, sku string) (store.SKU, error) {
	f.skuCustomer = customerID
	switch sku {
	case "MISSING":
		return store.SKU{}, store.ErrNotFound
	case "DUP":
		return store.SKU{}, store.ErrAmbiguousSKU
	}
	return store.SKU{SKU: sku, CustomerID: custA}, nil
}
func (f *fakeStore) SetReorderPoint(_ context.Context, customerID, sku string, rp int) (store.SKU, error) {
	f.skuCustomer, f.reorderPoint = customerID, rp
	return store.SKU{SKU: sku, CustomerID: custA, ReorderPoint: rp}, nil
}
func (f *fakeStore) SKUsByCode(_ context.Context, _ string, skus []string) ([]store.SKU, error) {
	return []store.SKU{{SKU: skus[0], Name: "Tee", WeightGrams: 180, LengthMM: 300, WidthMM: 200, HeightMM: 20, ReorderPoint: 9}}, nil
}
func (f *fakeStore) ListStock(_ context.Context, fl store.StockFilter) ([]store.StockLevel, int, error) {
	f.stockFilter = fl
	return []store.StockLevel{{CustomerID: custA, SKU: "TEE-M", WarehouseCode: "AMS1", OnHand: 10, Reserved: 3, Available: 7, ReorderPoint: 2}}, 1, nil
}
func (f *fakeStore) Availability(_ context.Context, _ string, skus []string) ([]store.Availability, error) {
	f.availSKUs = skus
	out := make([]store.Availability, len(skus))
	for i, s := range skus {
		out[i] = store.Availability{SKU: s}
	}
	return out, nil
}
func (f *fakeStore) CreateReceipt(_ context.Context, in store.ReceiptInput) (store.Receipt, error) {
	f.receiptInput = in
	if f.receiptErr != nil {
		return store.Receipt{}, f.receiptErr
	}
	return store.Receipt{ID: resID, CustomerID: in.CustomerID, WarehouseCode: in.WarehouseCode, Reference: in.Reference, Lines: in.Lines, CreatedBy: in.CreatedBy}, nil
}
func (f *fakeStore) Adjust(_ context.Context, in store.AdjustInput) (store.Adjustment, error) {
	if f.adjustErr != nil {
		return store.Adjustment{}, f.adjustErr
	}
	return store.Adjustment{SKU: in.SKU, Delta: in.Delta}, nil
}
func (f *fakeStore) ListMovements(context.Context, store.MovementFilter) ([]store.Movement, int, error) {
	return nil, 0, nil
}
func (f *fakeStore) ListReservations(_ context.Context, fl store.ReservationFilter) ([]store.Reservation, int, error) {
	f.resFilter = fl
	return nil, 0, nil
}
func (f *fakeStore) Reserve(_ context.Context, in store.ReserveInput) (store.Reservation, bool, error) {
	f.reserveInput = in
	if f.reserveErr != nil {
		return store.Reservation{}, false, f.reserveErr
	}
	return store.Reservation{
		ID: resID, OrderID: in.OrderID, WarehouseCode: "AMS1", Status: store.StatusActive,
		ExpiresAt: time.Date(2026, 11, 20, 11, 0, 0, 0, time.UTC), Lines: in.Lines,
	}, !f.reserveExists, nil
}
func (f *fakeStore) Release(_ context.Context, id string) error {
	f.released = id
	return f.releaseErr
}

func newTestServer(f *fakeStore) http.Handler {
	return NewServer(f, auth.NewVerifier(jwtSecret, serviceSecret, legacyToken, "inventory")).Handler()
}

func userJWT(t *testing.T, role, customerID string) string {
	t.Helper()
	c := jwt.MapClaims{
		"sub": "99999999-9999-4999-8999-999999999999", "email": "someone@parcelry.example",
		"role": role, "iss": "parcelry-core",
		"iat": time.Now().Unix(), "exp": time.Now().Add(time.Hour).Unix(),
	}
	if customerID != "" {
		c["customer_id"] = customerID
	} else {
		c["customer_id"] = nil
	}
	s, err := jwt.NewWithClaims(jwt.SigningMethodHS256, c).SignedString([]byte(jwtSecret))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func serviceJWT(t *testing.T) string {
	t.Helper()
	s, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{
		"iss": "core-api", "aud": "inventory", "scope": "internal",
		"iat": time.Now().Unix(), "exp": time.Now().Add(time.Minute).Unix(),
	}).SignedString([]byte(serviceSecret))
	if err != nil {
		t.Fatal(err)
	}
	return s
}

type resp struct {
	code   int
	header http.Header
	body   map[string]any
	raw    string
}

func call(t *testing.T, h http.Handler, method, path, token, body string) resp {
	t.Helper()
	var rd *bytes.Reader
	if body != "" {
		rd = bytes.NewReader([]byte(body))
	} else {
		rd = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, rd)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	out := resp{code: rec.Code, header: rec.Header(), raw: rec.Body.String()}
	if rec.Body.Len() > 0 {
		if err := json.Unmarshal(rec.Body.Bytes(), &out.body); err != nil {
			t.Fatalf("%s %s: non-JSON body %q", method, path, out.raw)
		}
	}
	return out
}

func errCode(r resp) string {
	e, _ := r.body["error"].(map[string]any)
	c, _ := e["code"].(string)
	return c
}

func TestHealthAndReady(t *testing.T) {
	f := &fakeStore{}
	h := newTestServer(f)
	if r := call(t, h, "GET", "/healthz", "", ""); r.code != 200 || r.body["status"] != "ok" {
		t.Errorf("healthz: %d %s", r.code, r.raw)
	}
	if r := call(t, h, "GET", "/readyz", "", ""); r.code != 200 {
		t.Errorf("readyz: %d", r.code)
	}
	f.pingErr = errors.New("down")
	if r := call(t, h, "GET", "/readyz", "", ""); r.code != 503 || errCode(r) != "not_ready" {
		t.Errorf("readyz when down: %d %s", r.code, r.raw)
	}
	if r := call(t, h, "GET", "/healthz", "", ""); r.code != 200 {
		t.Errorf("healthz must not depend on the database: %d", r.code)
	}
}

func TestRequestIDHeader(t *testing.T) {
	h := newTestServer(&fakeStore{})
	r := call(t, h, "GET", "/healthz", "", "")
	if r.header.Get("X-Request-Id") == "" {
		t.Error("no X-Request-Id assigned")
	}
	req := httptest.NewRequest("GET", "/healthz", nil)
	req.Header.Set("X-Request-Id", "abc-123")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if got := rec.Header().Get("X-Request-Id"); got != "abc-123" {
		t.Errorf("request id not propagated: %q", got)
	}
}

func TestV1RequiresUserToken(t *testing.T) {
	h := newTestServer(&fakeStore{})
	if r := call(t, h, "GET", "/v1/stock", "", ""); r.code != 401 || errCode(r) != "unauthorized" {
		t.Errorf("no token: %d %s", r.code, r.raw)
	}
	if r := call(t, h, "GET", "/v1/stock", serviceJWT(t), ""); r.code != 401 {
		t.Errorf("service token on /v1: %d", r.code)
	}
	if r := call(t, h, "GET", "/nope", "", ""); r.code != 404 || errCode(r) != "not_found" {
		t.Errorf("unknown route: %d %s", r.code, r.raw)
	}
}

func TestStockTenantScoping(t *testing.T) {
	f := &fakeStore{}
	h := newTestServer(f)

	// merchants are pinned to their customer whatever they ask for
	r := call(t, h, "GET", "/v1/stock?customer_id="+custB+"&sku=TEE-M&warehouse=AMS1", userJWT(t, "merchant_user", custA), "")
	if r.code != 200 {
		t.Fatalf("%d %s", r.code, r.raw)
	}
	if f.stockFilter.CustomerID != custA || f.stockFilter.SKU != "TEE-M" || f.stockFilter.Warehouse != "AMS1" {
		t.Errorf("filter = %+v", f.stockFilter)
	}
	items := r.body["items"].([]any)
	first := items[0].(map[string]any)
	for _, k := range []string{"customer_id", "sku", "warehouse_code", "on_hand", "reserved", "available", "reorder_point"} {
		if _, ok := first[k]; !ok {
			t.Errorf("stock item lacks %q", k)
		}
	}
	if r.body["total"].(float64) != 1 {
		t.Errorf("total = %v", r.body["total"])
	}

	// staff: everything by default, one customer on request
	call(t, h, "GET", "/v1/stock", userJWT(t, "staff", ""), "")
	if f.stockFilter.CustomerID != "" {
		t.Errorf("staff default scope = %q", f.stockFilter.CustomerID)
	}
	call(t, h, "GET", "/v1/stock?customer_id="+custB, userJWT(t, "staff", ""), "")
	if f.stockFilter.CustomerID != custB {
		t.Errorf("staff scoped = %q", f.stockFilter.CustomerID)
	}
	if r := call(t, h, "GET", "/v1/stock?customer_id=nope", userJWT(t, "staff", ""), ""); r.code != 400 {
		t.Errorf("bad customer_id: %d", r.code)
	}
}

func TestPagination(t *testing.T) {
	f := &fakeStore{}
	h := newTestServer(f)
	tok := userJWT(t, "staff", "")
	call(t, h, "GET", "/v1/stock", tok, "")
	if f.stockFilter.Limit != 50 || f.stockFilter.Offset != 0 {
		t.Errorf("defaults: %+v", f.stockFilter.Page)
	}
	call(t, h, "GET", "/v1/stock?limit=1000&offset=40", tok, "")
	if f.stockFilter.Limit != 200 || f.stockFilter.Offset != 40 {
		t.Errorf("clamped: %+v", f.stockFilter.Page)
	}
	for _, q := range []string{"limit=0", "limit=x", "offset=-1"} {
		if r := call(t, h, "GET", "/v1/stock?"+q, tok, ""); r.code != 400 || errCode(r) != "invalid_request" {
			t.Errorf("%s: %d %s", q, r.code, r.raw)
		}
	}
	// empty lists are [] not null
	if r := call(t, h, "GET", "/v1/movements", tok, ""); !strings.Contains(r.raw, `"items":[]`) {
		t.Errorf("movements body: %s", r.raw)
	}
}

func TestStockLevelsAliasIsDeprecated(t *testing.T) {
	h := newTestServer(&fakeStore{})
	tok := userJWT(t, "merchant_admin", custA)
	old := call(t, h, "GET", "/v1/stock-levels", tok, "")
	cur := call(t, h, "GET", "/v1/stock", tok, "")
	if old.code != 200 || old.raw != cur.raw {
		t.Errorf("alias differs: %d %s vs %s", old.code, old.raw, cur.raw)
	}
	if old.header.Get("Deprecation") == "" {
		t.Error("alias should send a Deprecation header")
	}
	if cur.header.Get("Deprecation") != "" {
		t.Error("/v1/stock must not be marked deprecated")
	}
}

func TestSKUEndpoints(t *testing.T) {
	f := &fakeStore{}
	h := newTestServer(f)
	admin := userJWT(t, "merchant_admin", custA)

	if r := call(t, h, "GET", "/v1/skus/TEE-M", admin, ""); r.code != 200 || r.body["sku"] != "TEE-M" || f.skuCustomer != custA {
		t.Errorf("get: %d %s scope=%q", r.code, r.raw, f.skuCustomer)
	}
	if r := call(t, h, "GET", "/v1/skus/MISSING", admin, ""); r.code != 404 {
		t.Errorf("missing: %d", r.code)
	}
	if r := call(t, h, "GET", "/v1/skus/DUP", userJWT(t, "staff", ""), ""); r.code != 409 || errCode(r) != "ambiguous_sku" {
		t.Errorf("ambiguous: %d %s", r.code, r.raw)
	}

	if r := call(t, h, "PATCH", "/v1/skus/TEE-M", admin, `{"reorder_point":12}`); r.code != 200 || f.reorderPoint != 12 || r.body["reorder_point"].(float64) != 12 {
		t.Errorf("patch: %d %s", r.code, r.raw)
	}
	if r := call(t, h, "PATCH", "/v1/skus/TEE-M", admin, `{"reorder_point":-1}`); r.code != 422 {
		t.Errorf("negative: %d", r.code)
	}
	if r := call(t, h, "PATCH", "/v1/skus/TEE-M", admin, `{}`); r.code != 422 {
		t.Errorf("missing field: %d", r.code)
	}
	if r := call(t, h, "PATCH", "/v1/skus/TEE-M", admin, `{nope`); r.code != 400 {
		t.Errorf("bad json: %d", r.code)
	}
	if r := call(t, h, "PATCH", "/v1/skus/TEE-M", userJWT(t, "merchant_user", custA), `{"reorder_point":1}`); r.code != 403 {
		t.Errorf("merchant_user patch: %d", r.code)
	}
}

func TestReceipts(t *testing.T) {
	f := &fakeStore{}
	h := newTestServer(f)
	staff := userJWT(t, "staff", "")
	body := `{"customer_id":"` + custA + `","warehouse_code":"AMS1","reference":"ASN-1001","lines":[{"sku":"TEE-M","quantity":40}]}`

	if r := call(t, h, "POST", "/v1/receipts", userJWT(t, "merchant_admin", custA), body); r.code != 403 {
		t.Errorf("merchant: %d", r.code)
	}
	r := call(t, h, "POST", "/v1/receipts", staff, body)
	if r.code != 201 || r.body["reference"] != "ASN-1001" {
		t.Fatalf("create: %d %s", r.code, r.raw)
	}
	if f.receiptInput.CreatedBy != "someone@parcelry.example" || f.receiptInput.Lines[0].Quantity != 40 {
		t.Errorf("input = %+v", f.receiptInput)
	}

	f.receiptErr = &store.UnknownSKUError{SKU: "TEE-M"}
	if r := call(t, h, "POST", "/v1/receipts", staff, body); r.code != 422 || errCode(r) != "unknown_sku" {
		t.Errorf("unknown sku: %d %s", r.code, r.raw)
	}
	f.receiptErr = store.ErrUnknownWarehouse
	if r := call(t, h, "POST", "/v1/receipts", staff, body); r.code != 422 || errCode(r) != "unknown_warehouse" {
		t.Errorf("unknown warehouse: %d %s", r.code, r.raw)
	}
	f.receiptErr = nil

	for name, b := range map[string]string{
		"no lines":     `{"customer_id":"` + custA + `","warehouse_code":"AMS1","lines":[]}`,
		"zero qty":     `{"customer_id":"` + custA + `","warehouse_code":"AMS1","lines":[{"sku":"A","quantity":0}]}`,
		"bad customer": `{"customer_id":"x","warehouse_code":"AMS1","lines":[{"sku":"A","quantity":1}]}`,
		"no warehouse": `{"customer_id":"` + custA + `","lines":[{"sku":"A","quantity":1}]}`,
	} {
		if r := call(t, h, "POST", "/v1/receipts", staff, b); r.code != 422 || errCode(r) != "validation_error" {
			t.Errorf("%s: %d %s", name, r.code, r.raw)
		}
	}
}

func TestAdjustments(t *testing.T) {
	f := &fakeStore{}
	h := newTestServer(f)
	staff := userJWT(t, "staff", "")
	body := `{"customer_id":"` + custA + `","warehouse_code":"AMS1","sku":"TEE-M","delta":-3,"reason":"damaged"}`

	if r := call(t, h, "POST", "/v1/adjustments", staff, body); r.code != 201 || r.body["delta"].(float64) != -3 {
		t.Errorf("create: %d %s", r.code, r.raw)
	}
	f.adjustErr = store.ErrNegativeStock
	if r := call(t, h, "POST", "/v1/adjustments", staff, body); r.code != 409 || errCode(r) != "insufficient_stock" {
		t.Errorf("negative: %d %s", r.code, r.raw)
	}
	if r := call(t, h, "POST", "/v1/adjustments", staff, strings.Replace(body, "-3", "0", 1)); r.code != 422 {
		t.Errorf("zero delta: %d", r.code)
	}
}

func TestReservationListFilters(t *testing.T) {
	f := &fakeStore{}
	h := newTestServer(f)
	tok := userJWT(t, "merchant_admin", custA)
	if r := call(t, h, "GET", "/v1/reservations?status=active&order_id="+order, tok, ""); r.code != 200 {
		t.Fatalf("%d %s", r.code, r.raw)
	}
	if f.resFilter.CustomerID != custA || f.resFilter.Status != "active" || f.resFilter.OrderID != order {
		t.Errorf("filter = %+v", f.resFilter)
	}
	if r := call(t, h, "GET", "/v1/reservations?status=held", tok, ""); r.code != 400 {
		t.Errorf("bad status: %d", r.code)
	}
	if r := call(t, h, "GET", "/v1/reservations?order_id=12", tok, ""); r.code != 400 {
		t.Errorf("bad order id: %d", r.code)
	}
}

func TestInternalAuth(t *testing.T) {
	h := newTestServer(&fakeStore{})
	path := "/internal/availability?customer_id=" + custA + "&sku=A"

	if r := call(t, h, "GET", path, "", ""); r.code != 401 {
		t.Errorf("no credentials: %d", r.code)
	}
	if r := call(t, h, "GET", path, userJWT(t, "staff", ""), ""); r.code != 401 {
		t.Errorf("user token on /internal: %d", r.code)
	}
	if r := call(t, h, "GET", path, serviceJWT(t), ""); r.code != 200 {
		t.Errorf("service token: %d %s", r.code, r.raw)
	}
	req := httptest.NewRequest("GET", path, nil)
	req.Header.Set("X-Internal-Token", legacyToken)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Errorf("legacy header: %d", rec.Code)
	}
}

func TestCreateReservation(t *testing.T) {
	f := &fakeStore{}
	h := newTestServer(f)
	tok := serviceJWT(t)
	body := `{"order_id":"` + order + `","customer_id":"` + custA + `","lines":[{"sku":"TEE-M","quantity":2}],"preferred_warehouse":"LEJ1"}`

	r := call(t, h, "POST", "/internal/reservations", tok, body)
	if r.code != 201 {
		t.Fatalf("create: %d %s", r.code, r.raw)
	}
	if r.body["reservation_id"] != resID || r.body["order_id"] != order || r.body["warehouse_code"] != "AMS1" ||
		r.body["status"] != "active" || r.body["expires_at"] != "2026-11-20T11:00:00Z" {
		t.Errorf("body = %s", r.raw)
	}
	if lines := r.body["lines"].([]any); len(lines) != 1 {
		t.Errorf("lines = %v", lines)
	}
	if f.reserveInput.PreferredWarehouse != "LEJ1" || f.reserveInput.CustomerID != custA {
		t.Errorf("input = %+v", f.reserveInput)
	}

	f.reserveExists = true
	if r := call(t, h, "POST", "/internal/reservations", tok, body); r.code != 200 || r.body["reservation_id"] != resID {
		t.Errorf("replay: %d %s", r.code, r.raw)
	}
	f.reserveExists = false

	f.reserveErr = &store.InsufficientStockError{Details: []reservation.Shortfall{{SKU: "TEE-M", Requested: 2, Available: 1}}}
	r = call(t, h, "POST", "/internal/reservations", tok, body)
	if r.code != 409 || errCode(r) != "insufficient_stock" {
		t.Fatalf("insufficient: %d %s", r.code, r.raw)
	}
	details := r.body["error"].(map[string]any)["details"].([]any)
	d := details[0].(map[string]any)
	if d["sku"] != "TEE-M" || d["requested"].(float64) != 2 || d["available"].(float64) != 1 {
		t.Errorf("details = %v", details)
	}
	f.reserveErr = errors.New("db gone")
	if r := call(t, h, "POST", "/internal/reservations", tok, body); r.code != 500 || errCode(r) != "internal_error" {
		t.Errorf("failure: %d %s", r.code, r.raw)
	}
	f.reserveErr = nil

	for name, b := range map[string]string{
		"bad order":  `{"order_id":"1","customer_id":"` + custA + `","lines":[{"sku":"A","quantity":1}]}`,
		"no lines":   `{"order_id":"` + order + `","customer_id":"` + custA + `"}`,
		"neg qty":    `{"order_id":"` + order + `","customer_id":"` + custA + `","lines":[{"sku":"A","quantity":-1}]}`,
		"blank sku":  `{"order_id":"` + order + `","customer_id":"` + custA + `","lines":[{"sku":" ","quantity":1}]}`,
		"no custmer": `{"order_id":"` + order + `","lines":[{"sku":"A","quantity":1}]}`,
	} {
		if r := call(t, h, "POST", "/internal/reservations", tok, b); r.code != 422 {
			t.Errorf("%s: %d %s", name, r.code, r.raw)
		}
	}
	if r := call(t, h, "POST", "/internal/reservations", tok, `not json`); r.code != 400 {
		t.Errorf("bad json: %d", r.code)
	}
}

func TestReleaseReservation(t *testing.T) {
	f := &fakeStore{}
	h := newTestServer(f)
	tok := serviceJWT(t)

	if r := call(t, h, "DELETE", "/internal/reservations/"+resID, tok, ""); r.code != 204 || f.released != resID || r.raw != "" {
		t.Errorf("release: %d %q", r.code, r.raw)
	}
	f.releaseErr = store.ErrCommitted
	if r := call(t, h, "DELETE", "/internal/reservations/"+resID, tok, ""); r.code != 409 || errCode(r) != "reservation_committed" {
		t.Errorf("committed: %d %s", r.code, r.raw)
	}
	f.releaseErr = store.ErrNotFound
	if r := call(t, h, "DELETE", "/internal/reservations/"+resID, tok, ""); r.code != 404 {
		t.Errorf("unknown: %d", r.code)
	}
	if r := call(t, h, "DELETE", "/internal/reservations/not-a-uuid", tok, ""); r.code != 404 {
		t.Errorf("malformed id: %d", r.code)
	}
}

func TestInternalLookups(t *testing.T) {
	f := &fakeStore{}
	h := newTestServer(f)
	tok := serviceJWT(t)

	r := call(t, h, "GET", "/internal/availability?customer_id="+custA+"&sku=A,%20B,,C", tok, "")
	if r.code != 200 || len(f.availSKUs) != 3 || f.availSKUs[1] != "B" {
		t.Errorf("availability: %d %s skus=%v", r.code, r.raw, f.availSKUs)
	}
	if _, hasTotal := r.body["total"]; hasTotal {
		t.Errorf("availability should be {items} only: %s", r.raw)
	}
	if r := call(t, h, "GET", "/internal/availability?sku=A", tok, ""); r.code != 400 {
		t.Errorf("no customer: %d", r.code)
	}
	if r := call(t, h, "GET", "/internal/availability?customer_id="+custA, tok, ""); r.code != 400 {
		t.Errorf("no sku: %d", r.code)
	}

	r = call(t, h, "GET", "/internal/skus?customer_id="+custA+"&sku=TEE-M", tok, "")
	if r.code != 200 {
		t.Fatalf("skus: %d %s", r.code, r.raw)
	}
	item := r.body["items"].([]any)[0].(map[string]any)
	if len(item) != 6 || item["weight_grams"].(float64) != 180 || item["height_mm"].(float64) != 20 {
		t.Errorf("sku item = %v", item)
	}
}
