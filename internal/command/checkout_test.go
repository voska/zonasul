package command

import (
	"encoding/json"
	"errors"
	"fmt"
	"github.com/alecthomas/kong"
	"github.com/voska/vtexkit/cli"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/voska/vtexkit/cli/errfmt"
	"github.com/voska/zonasul/internal/bff"
	"github.com/zalando/go-keyring"
)

const weightedCart = `{"id":"order","status":1,"orderAddressId":"address","shippingPolicy":{"id":"policy"},"subtotal":{"subtotal":120,"frete":17.9,"total":137.9},"items":[{"id":"11111111-1111-4111-8111-111111111111","skuId":"22222222-2222-4222-8222-222222222222","name":"Bread","orderedQuantity":0.52,"isStockAvailable":true,"isSkuAvailable":true,"sku":{"unitOfMeasure":2,"arithmeticFactor":0.13},"salePrice":10,"arithmeticFactorPrice":1.3,"totalPerProduct":5.2}]}`

func checkoutServer(t *testing.T, card bool) (*Runner, func()) {
	return checkoutServerWithCart(t, card, weightedCart)
}

func checkoutServerWithCart(t *testing.T, card bool, cart string) (*Runner, func()) {
	t.Helper()
	keyring.MockInit()
	_ = keyring.Set("zonasul-cli", "bff-session", `{"email":"test@example.invalid","token":"synthetic-token"}`)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" {
			t.Errorf("preview/dry-run wrote %s %s", r.Method, r.URL.Path)
			w.WriteHeader(500)
			return
		}
		data := `null`
		switch r.URL.Path {
		case "/users/me":
			data = `{"id":"synthetic-user","email":"test@example.invalid"}`
		case "/cart":
			data = cart
		case "/addresses":
			data = `[{"id":"address","isDefault":true}]`
		case "/payment-methods":
			data = `[]`
			if card {
				data = `[{"id":"card","paymentMethodId":1,"displayValue":"****0000"}]`
			}
		case "/submission-windows/policy":
			data = `[{"date":{"year":"2030","month":"1","day":"2"},"intervals":[{"id":"window","startTime":"13:00:00","endTime":"18:00:00","totalShippingCost":17.9}]}]`
		default:
			t.Errorf("unexpected route %s", r.URL.Path)
		}
		_, _ = w.Write([]byte(`{"success":true,"data":` + data + `}`))
	}))
	return &Runner{Client: bff.New(srv.URL, srv.Client()), stateDir: t.TempDir()}, srv.Close
}

func TestCheckoutPreviewNamesOnlyExplicitlyUnavailableItems(t *testing.T) {
	cart := strings.Replace(weightedCart, `"items":[`, `"items":[
		{"id":"33333333-3333-4333-8333-333333333333","name":"Catalog-only stock","availability":"outOfStock"},
		{"id":"44444444-4444-4444-8444-444444444444","name":"Sold out","isStockAvailable":false},
		{"id":"55555555-5555-4555-8555-555555555555","name":"Unavailable SKU","isSkuAvailable":false},
	`, 1)
	r, close := checkoutServerWithCart(t, true, cart)
	defer close()
	g := globals()
	g.CLI.JSON = true
	g.CLI.Checkout.Run.Window = 0
	g.CLI.Checkout.Run.Payment = "card"

	var runErr error
	preview := output(t, func() { _, runErr = r.Run("checkout run", g) })
	var result struct {
		Ready            bool
		Blockers         []string
		UnavailableItems []struct {
			Index    int
			ID, Name string
		}
	}
	var typed *errfmt.Error
	if err := json.Unmarshal([]byte(preview), &result); err != nil ||
		!errors.As(runErr, &typed) || typed.Code != 9 || result.Ready ||
		!reflect.DeepEqual(result.Blockers, []string{"item_unavailable: review cart"}) {
		t.Fatalf("preview=%s err=%v", preview, runErr)
	}
	items := result.UnavailableItems
	if len(items) != 2 || items[0].Index != 1 || items[0].Name != "Sold out" ||
		items[0].ID != "product:44444444-4444-4444-8444-444444444444" ||
		items[1].Index != 2 || items[1].Name != "Unavailable SKU" ||
		items[1].ID != "product:55555555-5555-4555-8555-555555555555" {
		t.Fatalf("wrong unavailable items: %+v", items)
	}
}

func TestCatalogReportsAvailabilityOnlyWhenExposed(t *testing.T) {
	const id = "11111111-1111-4111-8111-111111111111"
	const product = `"id":"` + id + `","skuId":"22222222-2222-4222-8222-222222222222","name":"Bread"`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var data string
		switch req.URL.Path {
		case "/products/search":
			data = `{"items":[{` + product + `},{"isSkuAvailable":false},{"isSkuAvailable":true,"isStockAvailable":true}]}`
		case "/products/" + id:
			if req.URL.Query().Get("includeUnavailable") != "true" {
				t.Error("product lookup must include out-of-stock products")
			}
			data = `{` + product + `,"availability":"outOfStock"}`
		default:
			t.Errorf("unexpected route %s", req.URL.Path)
		}
		_, _ = fmt.Fprintf(w, `{"success":true,"data":%s}`, data)
	}))
	defer srv.Close()
	r := &Runner{Client: bff.New(srv.URL, srv.Client())}
	g := globals()
	g.CLI.JSON = true
	g.CLI.Search.Query = "bread"
	g.CLI.Search.Limit = 3
	g.CLI.Product.SKU = "product:" + id

	type availability struct {
		Available            *bool
		AvailabilityVerified bool
	}
	var runErr error
	var search []availability
	result := output(t, func() { _, runErr = r.Run("search <query>", g) })
	if json.Unmarshal([]byte(result), &search) != nil || runErr != nil || len(search) != 3 ||
		search[0].Available != nil || search[0].AvailabilityVerified ||
		search[1].Available == nil || *search[1].Available || !search[1].AvailabilityVerified ||
		search[2].Available == nil || !*search[2].Available || !search[2].AvailabilityVerified {
		t.Fatalf("search=%s err=%v", result, runErr)
	}
	var detail availability
	result = output(t, func() { _, runErr = r.Run("product <sku>", g) })
	if json.Unmarshal([]byte(result), &detail) != nil || runErr != nil ||
		detail.Available == nil || *detail.Available || !detail.AvailabilityVerified {
		t.Fatalf("product=%s err=%v", result, runErr)
	}
}

func TestCartRemovalCommandsSendExplicitZerosAndVerifyCart(t *testing.T) {
	const sku = "22222222-2222-4222-8222-222222222222"
	const other = "44444444-4444-4444-8444-444444444444"
	const otherLine = `{"id":"33333333-3333-4333-8333-333333333333","skuId":"` + other +
		`","name":"Milk","orderedQuantity":2,"sku":{"unitOfMeasure":1}}`
	initial := strings.Replace(weightedCart, `"items":[`, `"items":[`+otherLine+",", 1)

	for _, tc := range []struct {
		name, command   string
		clears, refuses bool
	}{
		{"remove", "cart remove <index>", false, false},
		{"update zero", "cart update <index>", false, false},
		{"clear", "cart clear", true, false},
		{"refused", "cart remove <index>", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			keyring.MockInit()
			_ = keyring.Set("zonasul-cli", "bff-session", `{"email":"test@example.invalid","token":"synthetic-token"}`)
			paths := []string{}
			cart := initial
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				paths = append(paths, req.Method+" "+req.URL.Path)
				switch req.URL.Path {
				case "/users/me":
					_, _ = fmt.Fprint(w, `{"success":true,"data":{"id":"user","email":"test@example.invalid"}}`)
				case "/cart":
					_, _ = fmt.Fprintf(w, `{"success":true,"data":%s}`, cart)
				case "/cart/update":
					var payload struct {
						OrderID string
						Items   []bff.CartItem
					}
					want := []bff.CartItem{{SKUID: sku, Unit: 2}}
					if tc.clears {
						want = []bff.CartItem{{SKUID: other, Unit: 1}, {SKUID: sku, Unit: 2}}
					}
					if err := json.NewDecoder(req.Body).Decode(&payload); err != nil || req.Method != "PUT" ||
						payload.OrderID != "order" || !reflect.DeepEqual(payload.Items, want) {
						t.Errorf("wrong mutation: %+v, want %+v", payload, want)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					if tc.refuses {
						w.WriteHeader(http.StatusBadRequest)
						_, _ = fmt.Fprint(w, `{"success":false,"details":{"errorCode":1300,"detail":"private-data"}}`)
						return
					}
					items := otherLine
					if tc.clears {
						items = ""
					}
					cart = weightedCart[:strings.Index(weightedCart, `"items":[`)] + `"items":[` + items + `]}`
					_, _ = fmt.Fprint(w, `{"success":true,"data":[]}`)
				default:
					t.Errorf("unexpected route %s", req.URL.Path)
				}
			}))
			defer srv.Close()
			r := &Runner{Client: bff.New(srv.URL, srv.Client()), stateDir: t.TempDir()}
			g := globals()
			g.CLI.JSON = true
			g.CLI.Cart.Remove.Index = 1
			g.CLI.Cart.Update.Index = 1
			g.CLI.Cart.Update.Qty = 0
			var runErr error
			result := output(t, func() { _, runErr = r.Run(tc.command, g) })
			if tc.refuses {
				var typed *errfmt.Error
				if !errors.As(runErr, &typed) || typed.Code != 9 || !strings.Contains(runErr.Error(), "stock unavailable") ||
					strings.Contains(runErr.Error(), "private-data") || result != "" {
					t.Fatalf("result=%s err=%v", result, runErr)
				}
			} else {
				var rows []struct{ Name string }
				if json.Unmarshal([]byte(result), &rows) != nil || runErr != nil ||
					(tc.clears && len(rows) != 0) || (!tc.clears && (len(rows) != 1 || rows[0].Name != "Milk")) {
					t.Fatalf("cart=%s err=%v", result, runErr)
				}
			}
			want := []string{"GET /users/me", "GET /cart", "PUT /cart/update", "GET /cart"}
			if !reflect.DeepEqual(paths, want) {
				t.Fatalf("requests=%v want=%v", paths, want)
			}
		})
	}
}

func TestCheckoutPreviewReachesPaymentWithoutWriting(t *testing.T) {
	r, close := checkoutServer(t, false)
	defer close()
	g := globals()
	g.CLI.JSON = true
	g.CLI.Checkout.Run.Window = 0
	g.CLI.Checkout.Run.DryRun = true
	var runErr error
	text := output(t, func() { _, runErr = r.Run("checkout run", g) })
	var result struct {
		Stage              string
		Ready              bool
		SettlementVerified bool
		Blockers           []string
	}
	if json.Unmarshal([]byte(text), &result) != nil || result.Stage != "payment" || result.Ready || runErr == nil || len(result.Blockers) == 0 {
		t.Fatalf("preview=%s err=%v", text, runErr)
	}
	if !strings.Contains(text, "no_saved_card") {
		t.Fatal("missing actionable card blocker")
	}
}

func TestCartDryRunPreservesWeightAndOtherLines(t *testing.T) {
	r, close := checkoutServer(t, false)
	defer close()
	g := globals()
	g.CLI.JSON = true
	g.CLI.Cart.Update.Index = 0
	g.CLI.Cart.Update.Qty = 3
	g.CLI.Cart.Update.DryRun = true
	var runErr error
	text := output(t, func() { _, runErr = r.Run("cart update <index>", g) })
	if runErr != nil || !strings.Contains(text, `"quantity":0.39`) || !strings.Contains(text, `"quantity":3`) || !strings.Contains(text, `"dryRun":true`) {
		t.Fatalf("preview=%s err=%v", text, runErr)
	}
}

func TestDoctorPassesOnlyWithSavedCreditCard(t *testing.T) {
	for _, card := range []bool{false, true} {
		r, close := checkoutServer(t, card)
		g := globals()
		g.CLI.JSON = true
		var runErr error
		text := output(t, func() { _, runErr = r.Run("doctor", g) })
		close()
		var result struct{ Ready bool }
		if json.Unmarshal([]byte(text), &result) != nil || result.Ready != card || (runErr == nil) != card {
			t.Fatalf("card=%v report=%s err=%v", card, text, runErr)
		}
	}
}

func TestMissingCardPreventsConfirmedCheckoutWrites(t *testing.T) {
	r, close := checkoutServer(t, false)
	defer close()
	g := globals()
	g.CLI.JSON = true
	g.CLI.Checkout.Run.Window = 0
	g.CLI.Checkout.Run.Confirm = true
	g.CLI.Checkout.Run.Payment = "card"
	var err error
	_ = output(t, func() { _, err = r.Run("checkout run", g) })
	var typed *errfmt.Error
	if !errors.As(err, &typed) || typed.Code != 9 {
		t.Fatalf("err=%v", err)
	}
}

func TestConfirmedCheckoutNeverClaimsIssuerSettlement(t *testing.T) {
	const submittedID = "33333333-3333-4333-8333-333333333333"
	const nextCartID = "44444444-4444-4444-8444-444444444444"
	cart := strings.Replace(weightedCart, `"id":"order"`, `"id":"`+submittedID+`"`, 1)
	for _, tc := range []struct {
		name                                     string
		payFails, completionFails, readbackFails bool
	}{
		{name: "completed"},
		{name: "payment-failure", payFails: true},
		{name: "completion-failure", completionFails: true},
		{name: "readback-failure", readbackFails: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			keyring.MockInit()
			_ = keyring.Set("zonasul-cli", "bff-session", `{"email":"test@example.invalid","token":"synthetic-token"}`)
			pays, completions := 0, 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				data := `true`
				switch r.URL.Path {
				case "/users/me":
					data = `{"id":"synthetic-user","email":"test@example.invalid"}`
				case "/cart":
					data = cart
				case "/payment-methods":
					data = `[{"id":"card","paymentMethodId":1,"displayValue":"****0000","data":"private-card-token"}]`
				case "/submission-windows/policy":
					data = `[{"date":{"year":"2030","month":"1","day":"2"},"intervals":[{"id":"window","startTime":"13:00:00","endTime":"18:00:00","totalShippingCost":17.9}]}]`
				case "/gateway/orders/update":
					if r.Method != "POST" {
						t.Error("wrong window method")
					}
				case "/gateway/orders/" + submittedID:
					var order map[string]any
					_ = json.Unmarshal([]byte(cart), &order)
					order["acceptedOrderDetails"] = map[string]any{"scheduledDate": "2030-01-02", "scheduledStartTime": "13:00:00", "scheduledEndTime": "18:00:00"}
					if pays > 0 && !tc.payFails {
						if tc.readbackFails {
							w.WriteHeader(http.StatusServiceUnavailable)
							return
						}
						order["status"] = 300
					}
					encoded, _ := json.Marshal(order)
					data = string(encoded)
				case "/payments/card":
					pays++
					var body map[string]any
					if json.NewDecoder(r.Body).Decode(&body) != nil || body["userPaymentMethodId"] != "card" || body["paymentMethodId"] != float64(1) || body["orderId"] != submittedID || body["addressId"] != "address" {
						t.Error("wrong payment payload")
					}
					if tc.payFails {
						w.WriteHeader(503)
						_, _ = w.Write([]byte("private-server-body"))
						return
					}
				case "/gateway/payments/order-completion":
					completions++
					if tc.completionFails {
						w.WriteHeader(http.StatusServiceUnavailable)
						return
					}
					data = fmt.Sprintf(`{"newOrderId":%q}`, nextCartID)
				case "/gateway/orders/" + nextCartID:
					data = fmt.Sprintf(`{"id":%q,"status":1,"items":[],"subtotal":{"total":17.9}}`, nextCartID)
					t.Error("read the next empty cart instead of the submitted order")
				default:
					t.Errorf("unexpected route %s", r.URL.Path)
				}
				_, _ = w.Write([]byte(`{"success":true,"data":` + data + `}`))
			}))
			defer srv.Close()
			g := globals()
			g.CLI.JSON = true
			g.CLI.Checkout.Run.Window = 0
			g.CLI.Checkout.Run.Confirm = true
			g.CLI.Checkout.Run.Payment = "card"
			runner := &Runner{Client: bff.New(srv.URL, srv.Client()), stateDir: t.TempDir()}
			var err error
			text := output(t, func() { _, err = runner.Run("checkout run", g) })
			var typed *errfmt.Error
			if !errors.As(err, &typed) || typed.Code != 11 || pays != 1 {
				t.Fatalf("pays=%d err=%v", pays, err)
			}
			if tc.payFails && completions != 0 || !tc.payFails && completions != 1 {
				t.Fatalf("completions=%d", completions)
			}
			if !strings.Contains(text, `"status":"submitted_unverified"`) || !strings.Contains(text, `"settlementVerified":false`) {
				t.Fatalf("false success: %s", text)
			}
			var result struct {
				OrderID, CartID string
				StatusCode      *int
			}
			if json.Unmarshal([]byte(text), &result) != nil || result.OrderID != submittedID || result.CartID != submittedID {
				t.Fatalf("lost submitted order identity: %s", text)
			}
			if strings.Contains(text+err.Error(), nextCartID) {
				t.Fatalf("next cart leaked as order identity: output=%s err=%v", text, err)
			}
			if !strings.Contains(err.Error(), "inspect order "+submittedID) && !strings.Contains(err.Error(), "inspect orders "+submittedID) {
				t.Fatalf("missing submitted order recovery ID: %v", err)
			}
			if !tc.payFails && !tc.completionFails && !tc.readbackFails {
				if result.StatusCode == nil || *result.StatusCode != 300 {
					t.Fatalf("status is not from submitted order: %s", text)
				}
			} else if result.StatusCode != nil {
				t.Fatalf("unverified order status: %s", text)
			}
			if strings.Contains(text+err.Error(), "private-") {
				t.Fatal("private data in output")
			}
			// A new process must not repeat a payment while /cart still
			// reports the same open order, regardless of the first result.
			_ = output(t, func() {
				_, err = (&Runner{Client: bff.New(srv.URL, srv.Client()), stateDir: runner.stateDir}).Run("checkout run", g)
			})
			if !errors.As(err, &typed) || typed.Code != 11 || pays != 1 || !strings.Contains(err.Error(), "orders "+submittedID) {
				t.Fatalf("second confirmation: pays=%d err=%v", pays, err)
			}
		})
	}
}

func TestLegacyNumericCartIDRejectedBeforeNetwork(t *testing.T) {
	g := globals()
	g.CLI.Cart.Add.SKU = "9263"
	g.CLI.Cart.Add.Qty = 1
	_, err := (&Runner{Client: bff.New("http://127.0.0.1:1", nil)}).Run("cart add <sku>", g)
	var typed *errfmt.Error
	if !errors.As(err, &typed) || typed.Code != 2 {
		t.Fatalf("err=%v", err)
	}
}

func TestActualKongPathsReachBFF(t *testing.T) {
	for _, args := range [][]string{{"cart"}, {"cart", "add", "product:11111111-1111-4111-8111-111111111111"}, {"checkout", "--dry-run"}, {"orders", "11111111-1111-4111-8111-111111111111"}} {
		var c cli.CLI
		parser, err := kong.New(&c, Options("test")...)
		if err != nil {
			t.Fatal(err)
		}
		ctx, err := parser.Parse(args)
		if err != nil {
			t.Fatal(err)
		}
		keyring.MockInit()
		handled, err := (&Runner{}).Run(ctx.Command(), &cli.Globals{CLI: &c, Store: globals().Store})
		var typed *errfmt.Error
		if !handled || !errors.As(err, &typed) || typed.Code != 4 {
			t.Fatalf("path=%s handled=%v err=%v", ctx.Command(), handled, err)
		}
	}
}

func TestAddResolvesProductToDistinctSKUAndVerifiesCompleteCart(t *testing.T) {
	for _, mode := range []string{"merge", "append", "new", "dry-run"} {
		t.Run(mode, func(t *testing.T) {
			keyring.MockInit()
			_ = keyring.Set("zonasul-cli", "bff-session", `{"email":"test@example.invalid","token":"synthetic-token"}`)
			var original bff.Order
			_ = json.Unmarshal([]byte(weightedCart), &original)
			bread := original.Items[0]
			cart := original
			cart.Items = append([]bff.Product{}, original.Items...)
			if mode == "append" {
				cart.Items[0].SKUID = "33333333-3333-4333-8333-333333333333"
				cart.Items[0].SKU.Unit = 1
				cart.Items[0].QuantityOrdered = 2
			}
			active := mode != "new"
			if !active {
				cart.Items = []bff.Product{}
			}
			lookedUp, writes, reads := false, 0, 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if mode == "dry-run" && r.Method != "GET" {
					t.Errorf("dry-run made a write: %s", r.URL.Path)
				}
				var data any = true
				switch r.URL.Path {
				case "/users/me":
					data = map[string]any{"id": "synthetic-user", "email": "test@example.invalid"}
				case "/cart":
					if writes > 0 {
						reads++
					}
					if active {
						data = cart
					} else {
						data = ""
					}
				case "/products/11111111-1111-4111-8111-111111111111":
					lookedUp = true
					data = bread
				case "/addresses":
					data = []any{map[string]any{"id": "address", "isDefault": true}}
				case "/delivery-methods":
					data = map[string]any{"scheduledDelivery": []any{map[string]any{"shippingPolicyId": "policy"}}}
				case "/regionalizations/default":
					if !lookedUp {
						t.Error("created order before resolving product")
					}
					data = map[string]any{"orderId": "extra-empty"}
				case "/regionalizations":
					active = true
					data = map[string]any{"orderId": "order"}
				case "/cart/update":
					writes++
					var payload struct {
						Items []bff.CartItem `json:"items"`
					}
					if json.NewDecoder(r.Body).Decode(&payload) != nil ||
						len(payload.Items) != 1 || payload.Items[0].SKUID != bread.SKUID {
						t.Error("expected a change for the resolved SKU only")
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					added := bread
					added.QuantityOrdered = payload.Items[0].Quantity
					if mode == "merge" {
						cart.Items[0] = added
					} else {
						cart.Items = append(cart.Items, added)
					}
					data = []bff.Order{cart}
				case "/gateway/orders/order":
					data = cart
				default:
					t.Errorf("unexpected route %s", r.URL.Path)
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": data})
			}))
			defer srv.Close()
			g := globals()
			g.CLI.JSON = true
			g.CLI.Cart.Add.SKU = "product:" + bread.ID
			g.CLI.Cart.Add.Qty = 2
			g.CLI.Cart.Add.DryRun = mode == "dry-run"
			var err error
			text := output(t, func() { _, err = (&Runner{Client: bff.New(srv.URL, srv.Client())}).Run("cart add <sku>", g) })
			if err != nil {
				t.Fatal(err)
			}
			if mode == "dry-run" {
				if writes != 0 || !strings.Contains(text, `"quantity":6`) {
					t.Fatalf("preview=%s writes=%d", text, writes)
				}
				return
			}
			if writes != 1 || reads < 1 {
				t.Fatalf("writes=%d reads=%d", writes, reads)
			}
			expected := 0.26
			if mode == "merge" {
				expected = 0.78
			}
			found := false
			for _, p := range cart.Items {
				if p.SKUID == bread.SKUID {
					found = true
					if p.QuantityOrdered != expected {
						t.Fatalf("quantity=%v expected=%v", p.QuantityOrdered, expected)
					}
				}
			}
			if !found || !strings.Contains(text, bread.SKUID) {
				t.Fatal("product id was used as sku id")
			}
		})
	}
}

func TestCatalogOutputPreservesPackPriceAndExplicitProductHandle(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var o bff.Order
		_ = json.Unmarshal([]byte(weightedCart), &o)
		var data any = o.Items[0]
		if r.URL.Path == "/products/search" {
			if r.URL.Query().Get("term") != "bread" {
				t.Error("lost search query")
			}
			data = map[string]any{"items": o.Items}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": data})
	}))
	defer srv.Close()
	r := &Runner{Client: bff.New(srv.URL, srv.Client())}
	for _, product := range []bool{false, true} {
		g := globals()
		g.CLI.JSON = true
		g.CLI.Search.Query = "bread"
		g.CLI.Search.Limit = 2
		g.CLI.Product.SKU = "product:11111111-1111-4111-8111-111111111111"
		var err error
		text := output(t, func() { err = r.catalog(g, product) })
		if err != nil || !strings.Contains(text, `"price":130`) || !strings.Contains(text, `"pricePerUnit":1000`) || !strings.Contains(text, `"sku":"product:11111111-1111-4111-8111-111111111111"`) || !strings.Contains(text, `"skuId":"22222222-2222-4222-8222-222222222222"`) {
			t.Fatalf("product=%v output=%s err=%v", product, text, err)
		}
	}
}

func TestBFFDoesNotReadLegacyCVVEnvironment(t *testing.T) {
	t.Setenv("ZONASUL_CVV", "synthetic-cvv")
	var args cli.CLI
	parser, err := kong.New(&args, Options("test")...)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = parser.Parse([]string{"checkout", "--dry-run"}); err != nil {
		t.Fatal(err)
	}
	if args.Checkout.Run.CVV != "" {
		t.Fatal("legacy CVV environment entered BFF command")
	}
}

func TestCheckoutIgnoresPaymentEnvironment(t *testing.T) {
	t.Setenv("ZONASUL_CONFIRM", "true")
	t.Setenv("ZONASUL_PAYMENT", "card")
	t.Setenv("ZONASUL_WINDOW", "999")
	for _, explicit := range []bool{false, true} {
		t.Run(fmt.Sprint(explicit), func(t *testing.T) {
			r, close := checkoutServer(t, true)
			defer close()
			var args cli.CLI
			parser, err := kong.New(&args, Options("test")...)
			if err != nil {
				t.Fatal(err)
			}
			argv := []string{"checkout", "run", "--json"}
			if explicit {
				argv = append(argv, "--payment", "card", "--window", "0")
			}
			ctx, err := parser.Parse(argv)
			if err != nil {
				t.Fatal(err)
			}
			g := globals()
			g.CLI = &args
			text := output(t, func() { _, err = r.Run(ctx.Command(), g) })
			if args.Checkout.Run.Confirm || !strings.Contains(text, `"dryRun":true`) || !strings.Contains(text, `"stage":"payment"`) {
				t.Fatalf("environment submitted checkout: output=%s err=%v", text, err)
			}
			if explicit && (err != nil || !strings.Contains(text, `"ready":true`)) {
				t.Fatalf("explicit selection ignored: output=%s err=%v", text, err)
			}
			if !explicit && (args.Checkout.Run.Payment != "pix" || args.Checkout.Run.Window != -1) {
				t.Fatal("payment/window environment entered checkout")
			}
			entries, readErr := os.ReadDir(r.stateDir)
			if readErr != nil || len(entries) != 0 {
				t.Fatalf("preview recorded an attempt: entries=%v err=%v", entries, readErr)
			}
		})
	}
}

func TestCheckoutCannotPayWithoutAttemptStorage(t *testing.T) {
	r, close := checkoutServer(t, true)
	defer close()
	// A regular file cannot serve as a state directory.
	stateDir := filepath.Join(t.TempDir(), "state")
	if err := os.WriteFile(stateDir, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	r.stateDir = stateDir
	g := globals()
	g.CLI.Checkout.Run.Confirm = true
	g.CLI.Checkout.Run.Payment = "card"
	g.CLI.Checkout.Run.Window = 0
	_, err := r.Run("checkout run", g)
	var typed *errfmt.Error
	if !errors.As(err, &typed) || typed.Code != 10 {
		t.Fatalf("unrecorded checkout: err=%v", err)
	}
}

func TestReadyPreviewAndAdditiveExitCodeTable(t *testing.T) {
	r, close := checkoutServer(t, true)
	defer close()
	g := globals()
	g.CLI.JSON = true
	g.CLI.Checkout.Run.Window = 0
	g.CLI.Checkout.Run.Payment = "card"
	g.CLI.Checkout.Run.DryRun = true
	var err error
	text := output(t, func() { _, err = r.Run("checkout run", g) })
	if err != nil || !strings.Contains(text, `"ready":true`) {
		t.Fatalf("text=%s err=%v", text, err)
	}
	text = output(t, func() { _, err = r.Run("exit-codes", g) })
	var codes []errfmt.ExitCodeEntry
	if err != nil || json.Unmarshal([]byte(text), &codes) != nil || len(codes) != 12 || !reflect.DeepEqual(codes[:11], errfmt.ExitCodeTable()) || codes[11].Code != 11 || codes[11].Transient {
		t.Fatalf("codes=%s err=%v", text, err)
	}
}
