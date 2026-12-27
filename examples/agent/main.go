package main

import (
	"context"
	"fmt"
	"github.com/abhinav054/mentalist/sdk"
	"github.com/google/uuid"
	"log"
	"os"
)

func main() {
	client := sdk.Client{BaseURL: "http://localhost:8080", Token: os.Getenv("MEMORY_TOKEN")}
	ctx := context.Background()
	session := uuid.NewString()
	// Every completed turn uses the same ingestion call, including confirmations and corrections.
	for _, turn := range []struct{ prompt, response string }{{"Which cloud provider do we use?", "AWS"}, {"That's incorrect. We migrated to Azure.", "Understood, Azure is the current provider."}, {"Yes, that's correct.", "Thanks for confirming."}} {
		result, err := client.Ingest(ctx, sdk.IngestRequest{Key: uuid.NewString(), Session: session, Prompt: turn.prompt, Response: turn.response})
		if err != nil {
			log.Fatal(err)
		}
		fmt.Println("Queued turn:", result.InteractionID)
	}
	// Raw session examples are available now; learned memory appears after worker processing.
	memories, err := client.Retrieve(ctx, sdk.RetrieveRequest{Key: uuid.NewString(), Session: session, Prompt: "What cloud platform do we use?"})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println("Context for your next LLM call:\n" + memories.Context)
}
