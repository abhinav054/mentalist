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
	request := sdk.Request{Key: uuid.NewString(), Session: session, Conversation: "example", Prompt: "Which cloud provider do we use?", LLMModel: "example-agent", Semantics: sdk.Semantics{Intent: "cloud-provider", Entities: map[string]string{"project": "demo"}}}
	answer, ids, err := client.Run(ctx, request, func(ctx context.Context, prompt, memoryContext string) (string, error) { // Replace this function with any LLM provider. The memory service has no LLM dependency.
		fmt.Printf("Context supplied to agent:\n%s\n", memoryContext)
		return "AWS", nil
	})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(answer, ids)
	_, err = client.SubmitFeedback(ctx, sdk.Feedback{Key: uuid.NewString(), Session: session, Interaction: ids["interaction_id"], Answer: ids["answer_id"], Type: "explicit_correction", Message: "That's incorrect. We migrated to Azure.", Replacement: "Azure", Confidence: 1, Temporal: true})
	if err != nil {
		log.Fatal(err)
	}
}
