package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/spf13/cobra"
)

const catAPIBaseURL = "https://api.thecatapi.com/v1/images/search?limit=1"

// catImage represents a response item from The Cat API.
type catImage struct {
	ID  string `json:"id"`
	URL string `json:"url"`
}

// DescribeKittenInput is the (empty) input for the describe_kitten tool.
type DescribeKittenInput struct{}

// DescribeKittenOutput is the structured output returned by the tool.
type DescribeKittenOutput struct {
	Description string `json:"description" jsonschema:"description of the kitten and scene"`
	ImageURL    string `json:"image_url" jsonschema:"the original image URL from The Cat API"`
}

// fetchRandomCatImage calls The Cat API and returns the image metadata.
func fetchRandomCatImage(ctx context.Context, apiKey string) (*catImage, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, catAPIBaseURL, nil)
	if err != nil {
		return nil, fmt.Errorf("creating request: %w", err)
	}
	req.Header.Set("x-api-key", apiKey)

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetching cat image: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("cat API returned status %d", resp.StatusCode)
	}

	var images []catImage
	if err := json.NewDecoder(resp.Body).Decode(&images); err != nil {
		return nil, fmt.Errorf("decoding response: %w", err)
	}
	if len(images) == 0 {
		return nil, fmt.Errorf("no images returned from cat API")
	}
	return &images[0], nil
}

// downloadImage fetches the image bytes and returns them along with the MIME type.
func downloadImage(ctx context.Context, imageURL string) ([]byte, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, imageURL, nil)
	if err != nil {
		return nil, "", fmt.Errorf("creating image request: %w", err)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("downloading image: %w", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, "", fmt.Errorf("image download returned status %d", resp.StatusCode)
	}

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, "", fmt.Errorf("reading image body: %w", err)
	}

	mimeType := resp.Header.Get("Content-Type")
	if mimeType == "" {
		// Fall back to guessing from URL extension
		switch {
		case strings.HasSuffix(imageURL, ".png"):
			mimeType = "image/png"
		case strings.HasSuffix(imageURL, ".gif"):
			mimeType = "image/gif"
		case strings.HasSuffix(imageURL, ".webp"):
			mimeType = "image/webp"
		default:
			mimeType = "image/jpeg"
		}
	}

	return data, mimeType, nil
}

func main() {
	rootCmd := &cobra.Command{
		Use:   "kitten-description-server",
		Short: "An MCP server that fetches random cat images and describes them using sampling",
		RunE:  runServer,
	}

	if err := rootCmd.Execute(); err != nil {
		os.Exit(1)
	}
}

func runServer(cmd *cobra.Command, args []string) error {
	apiKey := os.Getenv("CAT_API_KEY")
	if apiKey == "" {
		return fmt.Errorf("CAT_API_KEY environment variable is required")
	}

	server := mcp.NewServer(
		&mcp.Implementation{
			Name:    "kitten-description-server",
			Version: "v1.0.0",
		},
		nil,
	)

	mcp.AddTool(server, &mcp.Tool{
		Name:        "describe_kitten",
		Description: "Fetches a random cat image from The Cat API and asks the LLM to identify the breed and describe the scene",
	}, makeDescribeKittenHandler(apiKey))

	ctx := cmd.Context()
	if err := server.Run(ctx, &mcp.StdioTransport{}); err != nil {
		return fmt.Errorf("server error: %w", err)
	}
	return nil
}

func makeDescribeKittenHandler(apiKey string) func(ctx context.Context, req *mcp.CallToolRequest, input DescribeKittenInput) (*mcp.CallToolResult, DescribeKittenOutput, error) {
	return func(ctx context.Context, req *mcp.CallToolRequest, input DescribeKittenInput) (*mcp.CallToolResult, DescribeKittenOutput, error) {
		// Step 1: Fetch a random cat image from The Cat API
		cat, err := fetchRandomCatImage(ctx, apiKey)
		if err != nil {
			return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{
				&mcp.TextContent{Text: fmt.Sprintf("Failed to fetch cat image: %v", err)},
			}}, DescribeKittenOutput{}, nil
		}

		// Step 2: Download the actual image bytes
		imgData, mimeType, err := downloadImage(ctx, cat.URL)
		if err != nil {
			return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{
				&mcp.TextContent{Text: fmt.Sprintf("Failed to download cat image: %v", err)},
			}}, DescribeKittenOutput{}, nil
		}

		// Step 3: Send a multi-modal sampling request to the client
		samplingResult, err := req.Session.CreateMessage(ctx, &mcp.CreateMessageParams{
			MaxTokens: 1024,
			SystemPrompt: "You are an expert on cat breeds and feline behavior. " +
				"When shown an image of a cat, identify the most likely breed (or mix) " +
				"and provide a vivid description of the scene, including the cat's " +
				"appearance, posture, expression, and surroundings.",
			Messages: []*mcp.SamplingMessage{
				{
					Role:    "user",
					Content: &mcp.ImageContent{Data: imgData, MIMEType: mimeType},
				},
				{
					Role:    "user",
					Content: &mcp.TextContent{Text: "Please identify the breed of the cat in this image and provide a detailed description of the scene."},
				},
			},
		})
		if err != nil {
			return &mcp.CallToolResult{IsError: true, Content: []mcp.Content{
				&mcp.TextContent{Text: fmt.Sprintf("Sampling request failed: %v", err)},
			}}, DescribeKittenOutput{}, nil
		}

		// Step 4: Extract the text response from the sampling result
		var description string
		if tc, ok := samplingResult.Content.(*mcp.TextContent); ok {
			description = tc.Text
		} else {
			description = "The model returned a non-text response."
		}

		return nil, DescribeKittenOutput{
			Description: description,
			ImageURL:    cat.URL,
		}, nil
	}
}
