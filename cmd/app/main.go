package main

import (
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"os"
	"slices"

	"github.com/kelseyhightower/envconfig"
	"github.com/stripe/stripe-go/v83/customer"
	"github.com/stripe/stripe-go/v83/paymentintent"
	"github.com/stripe/stripe-go/v83/paymentmethod"
	"github.com/stripe/stripe-go/v83/terminal/reader"

	"github.com/stripe/stripe-go/v83"
)

type config struct {
	HttpBind        string `envconfig:"http_bind" default:"0.0.0.0:8080"`
	RebillApiKey    string `envconfig:"rebill_api_key"`
	StripeSecretKey string `envconfig:"stripe_secret_key"`
	StripeReaderID  string `envconfig:"stripe_reader_id"`
	MetadataKey     string `envconfig:"metadata_key" default:"ents_terminal"`
	MetadataValue   string `envconfig:"metadata_value" default:"true"`
}

var c config

func init() {
	log.SetOutput(os.Stdout)
	log.SetPrefix("[stripe-terminal] ")
	log.SetFlags(log.LstdFlags | log.Lshortfile | log.Lmicroseconds)
}

func main() {
	err := envconfig.Process("ST", &c)
	if err != nil {
		log.Fatal(err)
	}

	stripe.Key = c.StripeSecretKey

	fs := http.FileServer(http.Dir("public"))
	http.Handle("/", fs)
	http.HandleFunc("/1/donation", handleDonationRequest)
	http.HandleFunc("/1/invoice", handleInvoiceRequest)
	http.HandleFunc("/1/rebill", handleRebillRequest)

	log.Printf("Listening on %s ...", c.HttpBind)
	log.Fatal(http.ListenAndServe(c.HttpBind, nil))
}

func handleInvoiceRequest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		AmountCents int64  `json:"amount_cents"`
		Description string `json:"description"`
		InvoiceID   string `json:"invoice_id"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		log.Println(err)
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	// Create a customer to attach to the invoice
	cus, err := customer.New(&stripe.CustomerParams{
		Name: stripe.String(fmt.Sprintf("Invoice:%s", req.InvoiceID)),
		Metadata: map[string]string{
			c.MetadataKey: c.MetadataValue,
			"route":       "invoice",
			"invoice_id":  req.InvoiceID,
		},
	})
	if err != nil {
		log.Println(err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	// Create a payment intent, with flags to retain the payment method
	pi, err := paymentintent.New(&stripe.PaymentIntentParams{
		Amount:      stripe.Int64(req.AmountCents),
		Currency:    stripe.String(stripe.CurrencyCAD),
		Description: stripe.String(req.Description),
		PaymentMethodTypes: stripe.StringSlice([]string{
			"card_present",
			"interac_present",
		}),
		//CaptureMethod: stripe.String("automatic"),
		Metadata: map[string]string{
			c.MetadataKey: c.MetadataValue,
			"route":       "invoice",
			"invoice_id":  req.InvoiceID,
		},
		// The bits which make this future-capable
		SetupFutureUsage: stripe.String("off_session"),
		Customer:         stripe.String(cus.ID),
	})
	if err != nil {
		log.Println(err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	// Send that to the terminal/reader
	terminal, err := reader.ProcessPaymentIntent(c.StripeReaderID, &stripe.TerminalReaderProcessPaymentIntentParams{
		PaymentIntent: stripe.String(pi.ID),
		ProcessConfig: &stripe.TerminalReaderProcessPaymentIntentProcessConfigParams{
			EnableCustomerCancellation: stripe.Bool(true),
			SkipTipping:                stripe.Bool(true),
			AllowRedisplay:             stripe.String("always"), // required for future-capable payments
		},
	})
	if err != nil {
		log.Println(err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if !slices.Contains([]stripe.TerminalReaderActionStatus{stripe.TerminalReaderActionStatusSucceeded, stripe.TerminalReaderActionStatusInProgress}, terminal.Action.Status) {
		log.Println("Payment failed")
		http.Error(w, "Payment failed", http.StatusInternalServerError)
		return
	}

	log.Printf("Payment started: %s (%d | %s)", pi.ID, pi.Amount, pi.Description)

	// Note: we don't need to capture it - Stripe will do that automatically per above
	// Stripe will also automatically attach the payment method to the customer (if possible)

	writeJson(w, map[string]any{
		"intent_id":   pi.ID,
		"customer_id": cus.ID,
	})
}

func handleRebillRequest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		CustomerID  string `json:"customer_id"`
		InvoiceID   string `json:"invoice_id"`
		AmountCents int64  `json:"amount_cents"`
		Description string `json:"description"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		log.Println(err)
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	iter := paymentmethod.List(&stripe.PaymentMethodListParams{
		Customer: stripe.String(req.CustomerID),
	})
	if iter.Err() != nil {
		log.Printf("Error listing payment methods for customer %s: %s", req.CustomerID, iter.Err())
		http.Error(w, iter.Err().Error(), http.StatusInternalServerError)
		return
	}
	var method string
	for iter.Next() {
		m := iter.PaymentMethod()
		if m == nil {
			log.Printf("No payment method found for customer %s", req.CustomerID)
			http.Error(w, "No payment method found for customer", http.StatusInternalServerError)
			return
		}
		method = m.ID
		break
	}

	pi, err := paymentintent.New(&stripe.PaymentIntentParams{
		Amount:        stripe.Int64(req.AmountCents),
		Currency:      stripe.String(stripe.CurrencyCAD),
		Description:   stripe.String(req.Description),
		CaptureMethod: stripe.String("automatic"),
		Customer:      stripe.String(req.CustomerID),
		Metadata: map[string]string{
			c.MetadataKey: c.MetadataValue,
			"route":       "rebill",
			"invoice_id":  req.InvoiceID,
		},
		PaymentMethod: stripe.String(method),
		AutomaticPaymentMethods: &stripe.PaymentIntentAutomaticPaymentMethodsParams{
			Enabled:        stripe.Bool(true),
			AllowRedirects: stripe.String(stripe.PaymentIntentAutomaticPaymentMethodsAllowRedirectsNever),
		},
		Confirm: stripe.Bool(true),
	})
	if err != nil {
		log.Println(err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	log.Printf("Rebill completed: %s (%d | %s) - %s", pi.ID, pi.Amount, pi.Description, pi.Status)

	writeJson(w, map[string]any{
		"intent_id": pi.ID,
	})
}

func handleDonationRequest(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		AmountCents int64  `json:"amount_cents"`
		Description string `json:"description"`
	}

	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		log.Println(err)
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	// Create the payment intent
	pi, err := paymentintent.New(&stripe.PaymentIntentParams{
		Amount:      stripe.Int64(req.AmountCents),
		Currency:    stripe.String(stripe.CurrencyCAD),
		Description: stripe.String(req.Description),
		PaymentMethodTypes: stripe.StringSlice([]string{
			"card_present",
			"interac_present",
		}),
		CaptureMethod: stripe.String("automatic"),
		Metadata: map[string]string{
			c.MetadataKey: c.MetadataValue,
			"route":       "donation",
		},
	})
	if err != nil {
		log.Println(err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	// Send that to the terminal/reader
	terminal, err := reader.ProcessPaymentIntent(c.StripeReaderID, &stripe.TerminalReaderProcessPaymentIntentParams{
		PaymentIntent: stripe.String(pi.ID),
		ProcessConfig: &stripe.TerminalReaderProcessPaymentIntentProcessConfigParams{
			EnableCustomerCancellation: stripe.Bool(true),
			SkipTipping:                stripe.Bool(true),
		},
	})
	if err != nil {
		log.Println(err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if !slices.Contains([]stripe.TerminalReaderActionStatus{stripe.TerminalReaderActionStatusSucceeded, stripe.TerminalReaderActionStatusInProgress}, terminal.Action.Status) {
		log.Println("Payment failed")
		http.Error(w, "Payment failed", http.StatusInternalServerError)
		return
	}

	log.Printf("Payment started: %s (%d | %s)", pi.ID, pi.Amount, pi.Description)

	// Note: we don't need to capture it - Stripe will do that automatically per above

	writeJson(w, map[string]any{
		"intent_id": pi.ID,
	})
}

func writeJson(w http.ResponseWriter, v interface{}) {
	w.Header().Set("Content-Type", "application/json")
	err := json.NewEncoder(w).Encode(v)
	if err != nil {
		log.Println(err)
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
}
