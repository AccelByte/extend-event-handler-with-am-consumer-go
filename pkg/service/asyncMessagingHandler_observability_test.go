// Copyright (c) 2026 AccelByte Inc. All Rights Reserved.
// This is licensed software from AccelByte Inc, for limitations
// and restrictions contact your company contract manager.

package service

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"testing"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/propagation"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"

	"extend-async-messaging/pkg/observability"
	pb "extend-async-messaging/pkg/pb/async_messaging"
)

// handle runs OnMessage inside a recorded SERVER span, the way otelgrpc calls it, and returns the
// span and the JSON log lines written for the message.
func handle(t *testing.T, h *AsyncMessagingHandler, msg *pb.ReceivedMessage) (sdktrace.ReadOnlySpan, []map[string]any, error) {
	t.Helper()

	recorder := tracetest.NewSpanRecorder()
	previousTP, previousProp := otel.GetTracerProvider(), otel.GetTextMapPropagator()
	otel.SetTracerProvider(sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder)))
	otel.SetTextMapPropagator(propagation.TraceContext{})
	t.Cleanup(func() {
		otel.SetTracerProvider(previousTP)
		otel.SetTextMapPropagator(previousProp)
	})

	var logs bytes.Buffer
	ctx := observability.ContextWithLogger(context.Background(), slog.New(slog.NewJSONHandler(&logs, nil)))
	ctx, span := otel.Tracer("test").Start(ctx, "AsyncMessagingConsumerService/onMessage", trace.WithSpanKind(trace.SpanKindServer))
	_, err := h.OnMessage(ctx, msg)
	span.End()

	var lines []map[string]any
	for _, raw := range strings.Split(strings.TrimSpace(logs.String()), "\n") {
		var line map[string]any
		if jsonErr := json.Unmarshal([]byte(raw), &line); jsonErr != nil {
			t.Fatalf("log line is not JSON: %q", raw)
		}
		lines = append(lines, line)
	}

	return recorder.Ended()[0], lines, err
}

func attributes(span sdktrace.ReadOnlySpan) map[string]string {
	got := map[string]string{}
	for _, kv := range span.Attributes() {
		got[string(kv.Key)] = kv.Value.AsString()
	}

	return got
}

func TestOnMessageTagsTheMessageAndNeverLogsTheBody(t *testing.T) {
	span, lines, err := handle(t, NewAsyncMessagingHandler(nil, "mygame", false), &pb.ReceivedMessage{
		Topic:    "PlayerJoined",
		Body:     `{"playerId":"player-1","note":"private player data"}`,
		Metadata: map[string]string{"PlayerId": "player-1", "TraceId": "ab-trace-1"},
	})
	if err != nil {
		t.Fatalf("OnMessage: %v", err)
	}

	want := map[string]string{
		observability.AttrMessagingDestinationName: "PlayerJoined",
		observability.AttrAGSUserID:                "player-1",
		observability.AttrAGSTraceID:               "ab-trace-1",
	}
	got := attributes(span)
	for k, v := range want {
		if got[k] != v {
			t.Errorf("span attribute %s = %q, want %q", k, got[k], v)
		}
		if lines[0][k] != v {
			t.Errorf("log field %s = %v, want %q", k, lines[0][k], v)
		}
	}
	for _, line := range lines {
		raw, _ := json.Marshal(line)
		if strings.Contains(string(raw), "private player data") {
			t.Errorf("message body leaked into the log: %s", raw)
		}
	}
	if span.SpanContext().TraceID().String() == "ab-trace-1" {
		t.Error("the AGS trace ID must not replace the OTel trace ID")
	}
}

func TestOnMessageLinksTheProducerSpan(t *testing.T) {
	const producerTrace = "0af7651916cd43dd8448eb211c80319c"
	span, _, err := handle(t, NewAsyncMessagingHandler(nil, "mygame", false), &pb.ReceivedMessage{
		Topic:    "PlayerJoined",
		Metadata: map[string]string{"traceparent": "00-" + producerTrace + "-b7ad6b7169203331-01"},
	})
	if err != nil {
		t.Fatalf("OnMessage: %v", err)
	}

	if len(span.Links()) != 1 || span.Links()[0].SpanContext.TraceID().String() != producerTrace {
		t.Fatalf("links = %v, want one link to the producer's span", span.Links())
	}
	if span.Parent().TraceID().String() == producerTrace {
		t.Error("the producer's span must be a link, not the parent")
	}
}

func TestOnMessageWithoutProducerContextAddsNoLink(t *testing.T) {
	span, _, err := handle(t, NewAsyncMessagingHandler(nil, "mygame", false), &pb.ReceivedMessage{Topic: "PlayerSaved"})
	if err != nil {
		t.Fatalf("OnMessage: %v", err)
	}
	if len(span.Links()) != 0 {
		t.Errorf("links = %v, want none", span.Links())
	}
}

func TestOnMessageRecordsABadMessageOnce(t *testing.T) {
	span, lines, err := handle(t, NewAsyncMessagingHandler(nil, "mygame", true), &pb.ReceivedMessage{
		Topic:    "PlayerJoined",
		Body:     "not json",
		Metadata: map[string]string{"PlayerId": "player-1"},
	})
	if err == nil {
		t.Fatal("OnMessage accepted a body that is not JSON")
	}
	if span.Status().Code != codes.Error {
		t.Errorf("span status = %v, want Error", span.Status().Code)
	}

	errors := 0
	for _, line := range lines {
		if line["level"] == "ERROR" {
			errors++
		}
	}
	if errors != 1 {
		t.Errorf("want exactly one ERROR line, got %d: %v", errors, lines)
	}
}
