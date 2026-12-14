package main

import (
	"context"
	"log"
	"os"
	"os/signal"
	"time"

	pepeunit "github.com/w7a8n1y4a/pepeunit_go_client"
)

func main() {
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt)
	defer cancel()

	unit, err := pepeunit.NewPepeunitClient(pepeunit.PepeunitClientConfig{
		EnvFilePath: ".env", EnableREST: true, EnableMQTT: true,
		FFConsoleLogEnable: true,
	})
	if err != nil {
		log.Fatal(err)
	}
	unit.SetErrorHandler(func(err error) { log.Print(err) })
	unit.SetEnvironmentHandler(func(settings *pepeunit.Settings) {
		log.Printf("State reports every %d seconds", settings.PU_STATE_SEND_INTERVAL)
	})
	unit.SetMQTTInputHandler(func(message pepeunit.MQTTMessage) {
		if message.Name == "input_counter" {
			log.Printf("Received input_counter: %s", message.Payload)
		}
	})
	if err := unit.Connect(ctx); err != nil {
		log.Fatal(err)
	}
	defer unit.Disconnect(context.Background())
	var counter int64
	var lastAttempt time.Time
	unit.RunMainCycle(ctx, func(unit *pepeunit.PepeunitClient) {
		seconds, ok := unit.GetSettings().GetInt("DELAY_PUB_MSG")
		if !ok || seconds < 0 || seconds > 3600 {
			seconds = 1
		}
		now := time.Now()
		if now.Sub(lastAttempt) < time.Duration(seconds)*time.Second {
			return
		}
		lastAttempt = now
		if err := unit.PublishToTopics(ctx, "output_counter", counter); err != nil {
			if ctx.Err() == nil {
				log.Printf("Publish output_counter: %v", err)
			}
			return
		}
		counter++
	})
}
