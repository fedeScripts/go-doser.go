package main

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

// === Configuración y Flags ===
type Config struct {
	Method         string
	URL            string
	Payload        []byte
	Threads        int
	ReportInterval time.Duration
	MaxReq         int
	NoColor        bool
	Headers        http.Header
}

type headerFlags []string

func (h *headerFlags) String() string     { return strings.Join(*h, ",") }
func (h *headerFlags) Set(v string) error { *h = append(*h, v); return nil }

func parseFlags() Config {
	var (
		getURL, postURL string
		payload         string
		threads         int
		noColor         bool
		hFlags          headerFlags
		reportS         int
		maxReq          int
	)

	flag.BoolVar(&noColor, "no-color", false, "Muestra la salida del script sin colores")
	flag.StringVar(&getURL, "g", "", "Usar método GET. Ej: -g <url>")
	flag.StringVar(&postURL, "p", "", "Usar método POST. Ej: -p <url>")
	flag.StringVar(&payload, "d", "", "Payload para POST (texto o k=v&x=y)")
	flag.Var(&hFlags, "H", "Cabeceras adicionales. Ej: -H 'Content-Type: application/json'")
	flag.IntVar(&threads, "t", 500, "Número de hilos a utilizar")
	flag.IntVar(&reportS, "report-interval", 5, "Intervalo de reporte en segundos")
	flag.IntVar(&maxReq, "max-req", 10000, "Cantidad máxima de requests a enviar")

	flag.Usage = func() {
		fmt.Println()
		fmt.Fprintf(os.Stderr, " [!] Uso: %s [opciones]\n\n", os.Args[0])
		fmt.Fprintln(os.Stderr, "  -h, --help \n\tMuestra la ayuda.")
		flag.PrintDefaults()
	}

	flag.Parse()

	if (getURL == "" && postURL == "") || (getURL != "" && postURL != "") {
		fmt.Println(colorize("\n [!] Debe especificar una URL válida para: -g o -p. \n", yellow, noColor))
		flag.Usage()
		os.Exit(1)
	}

	method := "GET"
	url := getURL
	if postURL != "" {
		method = "POST"
		url = postURL
	}

	if threads <= 0 {
		threads = 1
	}
	if reportS <= 0 {
		reportS = 2
	}
	if maxReq <= 0 {
		maxReq = 1000
	}

	if method == "GET" && payload != "" {
		fmt.Println(colorize(" [!] Error: --data/-d no es válido con método GET. Use -p para POST.\n", yellow, noColor))
		flag.Usage()
		os.Exit(1)
	}

	if threads > maxReq {
		msg := fmt.Sprintf(" [!] Error: El flag -t no puede ser mayor que --max-req (t=%d > max-req=%d).\n", threads, maxReq)
		fmt.Println(colorize(msg, yellow, noColor))
		flag.Usage()
		os.Exit(1)
	}

	commonHdr := make(http.Header)
	for _, h := range hFlags {
		parts := strings.SplitN(h, ":", 2)
		if len(parts) == 2 {
			k := strings.TrimSpace(parts[0])
			v := strings.TrimSpace(parts[1])
			commonHdr.Set(k, v)
		}
	}

	if method == "POST" && commonHdr.Get("Content-Type") == "" {
		commonHdr.Set("Content-Type", "application/x-www-form-urlencoded")
	}

	return Config{
		Method:         method,
		URL:            url,
		Payload:        []byte(payload),
		Threads:        threads,
		ReportInterval: time.Duration(reportS) * time.Second,
		MaxReq:         maxReq,
		NoColor:        noColor,
		Headers:        commonHdr,
	}
}

// === Inicialización y Cliente HTTP ===
func newHTTPClient() *http.Client {
	return &http.Client{
		Timeout: 15 * time.Second,
		Transport: &http.Transport{
			Proxy:               http.ProxyFromEnvironment,
			ForceAttemptHTTP2:   true,
			MaxIdleConns:        4096,
			MaxIdleConnsPerHost: 1024,
			MaxConnsPerHost:     2048,
			IdleConnTimeout:     30 * time.Second,
			DisableCompression:  false,
			DialContext: (&net.Dialer{
				Timeout:   5 * time.Second,
				KeepAlive: 30 * time.Second,
			}).DialContext,
			TLSHandshakeTimeout:   5 * time.Second,
			ExpectContinueTimeout: 1 * time.Second,
		},
	}
}

func makeTokens(n int) chan struct{} {
	tokens := make(chan struct{}, n)
	for i := 0; i < n; i++ {
		tokens <- struct{}{}
	}
	close(tokens)
	return tokens
}

// === Envío de request ===
func worker(ctx context.Context, cfg Config, client *http.Client, tokens <-chan struct{}, totalSent *atomic.Uint64) {
	for {
		select {
		case <-ctx.Done():
			return
		case _, ok := <-tokens:
			if !ok {
				return
			}
			var body io.Reader
			if cfg.Method == "POST" {
				body = bytes.NewReader(cfg.Payload)
			}
			req, err := http.NewRequestWithContext(ctx, cfg.Method, cfg.URL, body)
			if err != nil {
				continue
			}
			for k, vals := range cfg.Headers {
				for _, v := range vals {
					req.Header.Add(k, v)
				}
			}
			resp, err := client.Do(req)
			if err == nil && resp != nil {
				_ = resp.Body.Close()
			}
			totalSent.Add(1)
		}
	}
}

// === Output & Reporter ===
var (
	cyan   = "\033[36m"
	blue   = "\033[34m"
	yellow = "\033[33m"
	green  = "\033[32m"
	reset  = "\033[0m"
)

func colorize(s, c string, noColor bool) string {
	if noColor {
		return s
	}
	return c + s + reset
}

func printConfig(cfg Config, start time.Time) {
	fmt.Println()
	fmt.Println(colorize(" === Configuración de ejecución ===", cyan, cfg.NoColor))
	fmt.Printf("%s %s\n", colorize(" - Hora de inicio:", blue, cfg.NoColor), start.Format("15:04:05"))
	fmt.Printf("%s %s\n", colorize(" - Método:", blue, cfg.NoColor), cfg.Method)
	fmt.Printf("%s %s\n", colorize(" - URL:", blue, cfg.NoColor), cfg.URL)
	fmt.Printf("%s %d\n", colorize(" - Hilos:", blue, cfg.NoColor), cfg.Threads)
	fmt.Printf("%s %s\n", colorize(" - Intervalo de reporte:", blue, cfg.NoColor), cfg.ReportInterval.String())
	fmt.Printf("%s %d\n", colorize(" - Máximo de requests:", blue, cfg.NoColor), cfg.MaxReq)
	if len(cfg.Headers) > 0 {
		fmt.Printf("%s\n", colorize(" - Cabeceras adicionales:", blue, cfg.NoColor))
		for k, vals := range cfg.Headers {
			for _, v := range vals {
				fmt.Printf("  * %s: %s\n", k, v)
			}
		}
	}
}

func printStart(cfg Config) {
	fmt.Println()
	fmt.Println(colorize(" === Iniciando prueba DOS ===", yellow, cfg.NoColor))
}

func printInterrupt(cfg Config) {
	fmt.Println()
	fmt.Println(colorize(" [!] Ctrl+C -> Deteniendo ejecución y preparando resumen...", yellow, cfg.NoColor))
}

func printSummary(cfg Config, total uint64, elapsed float64) {
	avg := 0.0
	if elapsed > 0 {
		avg = float64(total) / elapsed
	}
	fmt.Println()
	fmt.Println(colorize(" === Resumen de ejecución ===", cyan, cfg.NoColor))
	fmt.Printf("%s %d\n", colorize(" - Total de solicitudes enviadas:", blue, cfg.NoColor), total)
	fmt.Printf("%s %.1fs\n", colorize(" - Duración total:", blue, cfg.NoColor), elapsed)
	fmt.Printf("%s %.1f req/s\n", colorize(" - Tasa promedio:", blue, cfg.NoColor), avg)
}

func reporter(ctx context.Context, cfg Config, done <-chan struct{}, totalSent *atomic.Uint64, start time.Time) {
	t := time.NewTicker(cfg.ReportInterval)
	defer t.Stop()

	var last uint64
	lastT := start

	for {
		select {
		case <-ctx.Done():
			return
		case <-done:
			return
		case now := <-t.C:
			cur := totalSent.Load()
			delta := cur - last
			dSec := now.Sub(lastT).Seconds()
			inst := 0.0
			if dSec > 0 {
				inst = float64(delta) / dSec
			}
			avg := 0.0
			allSec := now.Sub(start).Seconds()
			if allSec > 0 {
				avg = float64(cur) / allSec
			}
			fmt.Printf("%s %d solicitudes | %s %.1f req/s (inst), %.1f req/s (prom)\n",
				colorize(" Avance:", green, cfg.NoColor), cur,
				colorize("tasa:", green, cfg.NoColor), inst, avg)

			last, lastT = cur, now
		}
	}
}

// === Auxiliares ===
func preflightCheckStrict(ctx context.Context, client *http.Client, cfg Config) error {
	buildReq := func(method string) (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, method, cfg.URL, nil)
		if err != nil {
			return nil, fmt.Errorf("Check build %s: %v", method, err)
		}
		for k, vs := range cfg.Headers {
			for _, v := range vs {
				req.Header.Add(k, v)
			}
		}
		return req, nil
	}

	req, err := buildReq(http.MethodHead)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("Check URL: error (HEAD): %v", err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()

	if resp.StatusCode >= 200 && resp.StatusCode <= 299 {
		fmt.Println()
		fmt.Fprintln(os.Stderr, colorize(fmt.Sprintf("[i] Check URL: %s (HEAD)", resp.Status), green, cfg.NoColor))
		return nil
	}

	if resp.StatusCode == http.StatusMethodNotAllowed || resp.StatusCode == http.StatusNotImplemented {
		req2, err2 := buildReq(http.MethodGet)
		if err2 != nil {
			return err2
		}
		resp2, err2 := client.Do(req2)
		if err2 != nil {
			return fmt.Errorf("Check URL: error GET %v", err2)
		}
		io.Copy(io.Discard, resp2.Body)
		resp2.Body.Close()

		if resp2.StatusCode >= 200 && resp2.StatusCode <= 299 {
			fmt.Println()
			fmt.Fprintln(os.Stderr, colorize(fmt.Sprintf("[i] Check URL: %s (GET)", resp2.Status), green, cfg.NoColor))
			return nil
		}
		return fmt.Errorf("Check GET no estricto: %s (solo 2xx permitido)", resp2.Status)
	}

	return fmt.Errorf("Check HEAD no estricto: %s (solo 2xx permitido)", resp.Status)
}

// === main ===
var totalSent atomic.Uint64

func main() {
	cfg := parseFlags()
	client := newHTTPClient()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Señales (Ctrl+C)
	sigCh := make(chan os.Signal, 1)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	go func() {
		<-sigCh
		fmt.Println()
		printInterrupt(cfg)
		cancel()
	}()

	if err := preflightCheckStrict(ctx, client, cfg); err != nil {
		fmt.Fprintln(os.Stderr, colorize(fmt.Sprintf("[!] Check falló (estricto 2xx): %v", err), yellow, cfg.NoColor))
		os.Exit(3) // 3 = error de red
	}

	start := time.Now()
	printConfig(cfg, start)
	printStart(cfg)

	tokens := makeTokens(cfg.MaxReq)

	doneReport := make(chan struct{})
	go reporter(ctx, cfg, doneReport, &totalSent, start)

	var wg sync.WaitGroup
	wg.Add(cfg.Threads)
	for i := 0; i < cfg.Threads; i++ {
		go func() {
			defer wg.Done()
			worker(ctx, cfg, client, tokens, &totalSent)
		}()
	}

	wg.Wait()
	close(doneReport)

	elapsed := time.Since(start).Seconds()
	total := totalSent.Load()
	printSummary(cfg, total, elapsed)
}
