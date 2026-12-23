// Package sdk provides a provider-independent client for the before/after agent lifecycle.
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

type Request = m.Request
type Feedback = m.Feedback
type Retrieval = m.Retrieval
type Answer = m.Answer
type Semantics = m.Semantics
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
func (c *Client) Before(ctx context.Context, r Request) (Retrieval, error) {
	var out Retrieval
	err := c.call(ctx, "retrieve", r, &out)
	return out, err
}
func (c *Client) After(ctx context.Context, r Request) (map[string]string, error) {
	var out map[string]string
	err := c.call(ctx, "interactions", r, &out)
	return out, err
}
func (c *Client) SubmitFeedback(ctx context.Context, f Feedback) (Answer, error) {
	var out Answer
	err := c.call(ctx, "feedback", f, &out)
	return out, err
}

// Run preserves the retrieval receipt and records every successful LLM response. Use distinct stable keys for retries.
func (c *Client) Run(ctx context.Context, r Request, llm func(context.Context, string, string) (string, error)) (string, map[string]string, error) {
	before := r
	before.Key = r.Key + ":retrieve"
	mem, err := c.Before(ctx, before)
	if err != nil {
		return "", nil, err
	}
	response, err := llm(ctx, r.Prompt, mem.Context)
	if err != nil {
		return "", nil, err
	}
	r.Response = response
	r.RetrievalID = mem.ID
	for _, hit := range mem.Matches {
		r.Retrieved = append(r.Retrieved, hit.Answer.ID)
	}
	ids, err := c.After(ctx, r)
	return response, ids, err
}

// Next processes a subsequent user message against an explicitly targeted previous response before retrieval.
func (c *Client) Next(ctx context.Context, r Request, f Feedback) (Retrieval, error) {
	if _, err := c.SubmitFeedback(ctx, f); err != nil {
		return Retrieval{}, err
	}
	return c.Before(ctx, r)
}
