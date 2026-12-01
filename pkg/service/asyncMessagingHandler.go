// Copyright (c) 2025-2026 AccelByte Inc. All Rights Reserved.
// This is licensed software from AccelByte Inc, for limitations
// and restrictions contact your company contract manager.

package service

import (
	"context"
	"encoding/json"
	"log/slog"

	"go.opentelemetry.io/otel/attribute"
	"google.golang.org/protobuf/types/known/emptypb"

	"extend-async-messaging/pkg/observability"
	pb "extend-async-messaging/pkg/pb/async_messaging"

	"github.com/AccelByte/accelbyte-go-sdk/cloudsave-sdk/pkg/cloudsaveclient/admin_game_record"
	"github.com/AccelByte/accelbyte-go-sdk/services-api/pkg/service/cloudsave"
)

// Message metadata keys.
const (
	metadataPlayerID = "PlayerId"
	// metadataTraceID carries the AGS trace ID. It is not the OTel trace ID.
	metadataTraceID = "TraceId"
)

type PlayerJoinedEvent struct {
	EventType string `json:"eventType"`
	PlayerId  string `json:"playerId"`
	Timestamp string `json:"timestamp"`
}

type AsyncMessagingHandler struct {
	pb.UnimplementedAsyncMessagingConsumerServiceServer
	csStorage    *cloudsave.AdminGameRecordService
	namespace    string
	storeEnabled bool
}

func NewAsyncMessagingHandler(csStorage *cloudsave.AdminGameRecordService, namespace string, storeEnabled bool) *AsyncMessagingHandler {
	return &AsyncMessagingHandler{
		csStorage:    csStorage,
		namespace:    namespace,
		storeEnabled: storeEnabled,
	}
}

func (h *AsyncMessagingHandler) OnMessage(ctx context.Context, msg *pb.ReceivedMessage) (*emptypb.Empty, error) {
	ctx = tagMessage(ctx, msg)
	logger := observability.LoggerFromContext(ctx)

	// The body is not logged: it is message content, which may hold player data.
	logger.InfoContext(ctx, "received message")

	playerId, exists := msg.Metadata[metadataPlayerID]
	if exists {

		if h.storeEnabled {
			var event PlayerJoinedEvent
			err := json.Unmarshal([]byte(msg.Body), &event)
			if err != nil {
				observability.RecordError(ctx, err, "failed to unmarshal PlayerJoinedEvent")
				return &emptypb.Empty{}, err
			}

			input := &admin_game_record.AdminPostGameRecordHandlerV1Params{
				Body:      &event,
				Key:       "player_joined_event_" + playerId,
				Namespace: h.namespace,
				Context:   ctx,
			}

			logger.InfoContext(ctx, "storing PlayerJoinedEvent to CloudSave", slog.String(observability.AttrAGSNamespace, h.namespace))
			_, err = h.csStorage.AdminPostGameRecordHandlerV1Short(input)
			if err != nil {
				observability.RecordError(ctx, err, "failed to store PlayerJoinedEvent to CloudSave")
				return &emptypb.Empty{}, err
			}
		}

	} else {
		logger.InfoContext(ctx, "PlayerId not found in metadata")
	}

	return &emptypb.Empty{}, nil
}

// tagMessage records the message's identity (topic, player, AGS trace ID) on the gRPC SERVER span
// and on the logger in the returned context, so every line logged for this message carries it.
//
// When the producer put its trace context in the metadata, the producer's span is added as a link
// rather than a parent: the message is handled on its own schedule, not as part of the producer's
// request.
func tagMessage(ctx context.Context, msg *pb.ReceivedMessage) context.Context {
	attrs := []attribute.KeyValue{attribute.String(observability.AttrMessagingDestinationName, msg.GetTopic())}
	if playerID := msg.GetMetadata()[metadataPlayerID]; playerID != "" {
		attrs = append(attrs, attribute.String(observability.AttrAGSUserID, playerID))
	}
	if traceID := msg.GetMetadata()[metadataTraceID]; traceID != "" {
		attrs = append(attrs, attribute.String(observability.AttrAGSTraceID, traceID))
	}

	span := observability.SpanFromContext(ctx)
	span.SetAttributes(attrs...)
	if link := observability.LinkFromCarrier(msg.GetMetadata()); link.SpanContext.IsValid() {
		span.AddLink(link)
	}

	logAttrs := make([]slog.Attr, 0, len(attrs))
	for _, kv := range attrs {
		logAttrs = append(logAttrs, slog.String(string(kv.Key), kv.Value.AsString()))
	}

	return observability.LoggerWith(ctx, logAttrs...)
}
