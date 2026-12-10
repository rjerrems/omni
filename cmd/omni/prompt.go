package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
)

// extraInput detects data already waiting on stdin without blocking on a
// producer. Interactive terminals, already-closed empty pipes and open pipes
// with no pending data are not prompt sources: agent harnesses often leave an
// idle stdin pipe open while passing the prompt as an argument.
func extraInput(ctx context.Context, reader io.Reader) (bool, error) {
	if sized, ok := reader.(interface{ Len() int }); ok {
		return sized.Len() > 0, nil
	}
	if file, ok := reader.(*os.File); ok {
		info, err := file.Stat()
		if err != nil {
			return false, fmt.Errorf("stat stdin: %w", err)
		}
		if info.Mode()&os.ModeCharDevice != 0 {
			return false, nil
		}
		ready, err := fdReady(int(file.Fd()))
		if err != nil {
			return false, err
		}
		if !ready {
			return false, nil
		}
	}
	data, err := readPrompt(ctx, io.LimitReader(reader, 1))
	return len(data) > 0, err
}

func promptSource(ctx context.Context, args []string, promptFlag string, hasPromptFlag bool, file string, stdin io.Reader) (string, error) {
	if hasPromptFlag {
		if file != "" || len(args) > 0 {
			return "", fmt.Errorf("prompt flag conflicts with prompt file or positional prompt")
		}
		extra, err := extraInput(ctx, stdin)
		if err != nil {
			return "", err
		}
		if extra {
			return "", fmt.Errorf("stdin conflicts with prompt flag")
		}
		return sanitizePrompt(promptFlag), nil
	}
	if file != "" && len(args) > 0 {
		return "", fmt.Errorf("prompt file conflicts with positional prompt or stdin sentinel")
	}
	useStdin := file == "-" || file == "" && (len(args) == 0 || len(args) == 1 && args[0] == "-")
	if useStdin {
		data, err := readPrompt(ctx, stdin)
		return sanitizePrompt(string(data)), err
	}
	extra, err := extraInput(ctx, stdin)
	if err != nil {
		return "", err
	}
	if extra {
		return "", fmt.Errorf("stdin conflicts with prompt file or positional prompt")
	}
	if file != "" {
		data, readErr := os.ReadFile(file)
		if readErr != nil {
			return "", fmt.Errorf("read prompt file: %w", readErr)
		}
		return sanitizePrompt(string(data)), nil
	}
	return sanitizePrompt(strings.Join(args, " ")), nil
}

// sanitizePrompt strips an accidental leading /omni, /claude, or /codex slash
// command token when followed by whitespace and non-empty prompt text.
func sanitizePrompt(prompt string) string {
	trimmed := strings.TrimSpace(prompt)
	for _, prefix := range []string{"/omni", "/claude", "/codex"} {
		if !strings.HasPrefix(trimmed, prefix) {
			continue
		}
		rest := trimmed[len(prefix):]
		if len(rest) == 0 || (rest[0] != ' ' && rest[0] != '\t' && rest[0] != '\n' && rest[0] != '\r') {
			continue
		}
		stripped := strings.TrimLeft(rest, " \t\r\n")
		if stripped != "" {
			return stripped
		}
	}
	return prompt
}

func readPrompt(ctx context.Context, reader io.Reader) ([]byte, error) {
	type result struct {
		data []byte
		err  error
	}
	done := make(chan result, 1)
	go func() {
		data, err := io.ReadAll(reader)
		done <- result{data, err}
	}()
	select {
	case <-ctx.Done():
		if deadliner, ok := reader.(interface{ SetReadDeadline(time.Time) error }); ok {
			if deadliner.SetReadDeadline(time.Now()) == nil {
				<-done
			}
		}
		return nil, context.Cause(ctx)
	case res := <-done:
		return res.data, res.err
	}
}
