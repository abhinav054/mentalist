// Package sdk exposes Mentalist's two consumer operations: ingestion and retrieval.
package sdk

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	m "github.com/abhinav054/mentalist/internal/memory"
	"io"
	"net/http"
	"strings"
	"time"
)

type IngestRequest = m.IngestRequest
type RetrieveRequest = m.RetrieveRequest
type IngestResult = m.IngestResult
type Retrieval = m.Retrieval
type Client struct {
	BaseURL string
	Token   string
	HTTP    *http.Client
}

func (c *Client) call(ctx context.Context, path string, in, out any) error {
	body, err := json.Marshal(in)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(c.BaseURL, "/")+"/v1/memory/"+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.Token)
	req.Header.Set("Content-Type", "application/json")
	client := c.HTTP
	if client == nil {
		client = &http.Client{Timeout: 35 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 300 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("memory API %d: %s", resp.StatusCode, raw)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(out)
}
func (c *Client) Ingest(ctx context.Context, input IngestRequest) (IngestResult, error) {
	var result IngestResult
	err := c.call(ctx, "ingest", input, &result)
	return result, err
}
func (c *Client) Retrieve(ctx context.Context, input RetrieveRequest) (Retrieval, error) {
	var result Retrieval
	err := c.call(ctx, "retrieve", input, &result)
	return result, err
}

// Run retrieves context, invokes any LLM, and ingests the completed turn.
// No feedback IDs, reinforcement calls, intent annotations or retrieval receipts are required.
func (c *Client) Run(ctx context.Context, input IngestRequest, llm func(context.Context, string, string) (string, error)) (string, IngestResult, error) {
	mem, err := c.Retrieve(ctx, RetrieveRequest{Key: input.Key + ":retrieve", Session: input.Session, Conversation: input.Conversation, Prompt: input.Prompt, Context: input.Context})
	if err != nil {
		return "", IngestResult{}, err
	}
	response, err := llm(ctx, input.Prompt, mem.Context)
	if err != nil {
		return "", IngestResult{}, err
	}
	input.Response = response
	result, err := c.Ingest(ctx, input)
	return response, result, err
}
