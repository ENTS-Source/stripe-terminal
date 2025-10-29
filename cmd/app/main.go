package main

import (
	"encoding/json"
	"log"
	"net/http"
	"os"
	"slices"

	"github.com/kelseyhightower/envconfig"
	"github.com/stripe/stripe-go/v83/paymentintent"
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

	log.Printf("Listening on %s ...", c.HttpBind)
	log.Fatal(http.ListenAndServe(c.HttpBind, nil))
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
