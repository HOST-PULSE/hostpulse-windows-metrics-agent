package main

import (
	"fmt"
	"os"
	"time"

	// Укажи название своего модуля из go.mod, например:
	"windows-metric-agent/services"
)

func main() {
	fmt.Println("=== Универсальный Go-агент метрик HostPulse под Windows запущен ===")

	metricsURL := os.Getenv("HOSTPULSE_METRICS_URL")
	if metricsURL == "" {
		metricsURL = "https://hostpulse.link"
	}

	agentToken := os.Getenv("HOSTPULSE_TOKEN")
	if agentToken == "" {
		fmt.Println(" [⚠️ WARNING] HOSTPULSE_TOKEN не задан. Используется дефолтный токен.")
		agentToken = "default_windows_token_123"
	}

	fmt.Printf(" [INFO] Эндпоинт отправки телеметрии: %s\n", metricsURL)

	edgeRouter := services.InitEdgeClient(metricsURL, 6, 20*time.Second)
	defer edgeRouter.Stop()

	services.StartMetricsPoller(metricsURL, agentToken)
}
