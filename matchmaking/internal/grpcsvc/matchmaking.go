package grpcsvc

import (
	"context"
	"fmt"

	"github.com/golang-jwt/jwt/v5"
	"github.com/google/uuid"
	matchmakingv1 "github.com/purplepudding/bricks/api/pkg/pb/bricks/v1/matchmaking"
	"github.com/purplepudding/bricks/matchmaking/internal/core"
	"go.opentelemetry.io/otel/attribute"
	otcodes "go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

// Matchmaker interface for matchmaking logic
type Matchmaker interface {
	RequestMatch(ctx context.Context, queueID string, playerID string) (<-chan []core.Player, error)
}

// MatchmakingService holds matchmaking service logic
type MatchmakingService struct {
	matchmakingv1.UnimplementedMatchmakingServiceServer
	matchmaker Matchmaker // Matchmaker interface implementation
	bus        core.MatchmakingBus
}

// NewMatchmakingService creates a new instance of MatchmakingService with provided matchmaker
func NewMatchmakingService(m Matchmaker, bus core.MatchmakingBus) *MatchmakingService {
	return &MatchmakingService{
		matchmaker: m,
		bus:        bus,
	}
}

// RequestMatch implements the MatchmakingService server method, delegates to the internal matchmaker
func (s *MatchmakingService) RequestMatch(req *matchmakingv1.RequestMatchRequest, svr matchmakingv1.MatchmakingService_RequestMatchServer) error {
	ctx := svr.Context()

	//TODO pull this up into a general interceptor func
	span := trace.SpanFromContext(ctx)
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return s.reportError(span, fmt.Errorf("metadata not found"))
	}
	for k, v := range md {
		span.SetAttributes(
			attribute.StringSlice("metadata."+k, v),
		)
	}

	// Extract player ID from JWT in request metadata
	playerID, err := extractPlayerID(ctx)
	if err != nil {
		return s.reportError(span, err)
	}

	span.SetAttributes(
		attribute.String("player.id", playerID),
	)

	// Call the matchmaker interface to persist and enqueue the player.
	// TODO(multi-queue): the queue id arrives on RequestMatchRequest and is
	// validated against the live registry (empty → default queue); until the
	// proto lands, enroll on the empty id placeholder.
	resChan, err := s.matchmaker.RequestMatch(ctx, "", playerID)
	if err != nil {
		return s.reportError(span, err)
	}

	// Send an awaiting match response
	err = svr.Send(&matchmakingv1.RequestMatchResponse{
		Update: &matchmakingv1.RequestMatchResponse_AwaitingMatch{},
	})
	if err != nil {
		return s.reportError(span, err)
	}

	// Subscribe to per-player match notifications via the bus
	matchChan, err := s.bus.SubscribeMatch(ctx, playerID)
	if err != nil {
		return s.reportError(span, err)
	}

	// Wait for match events from the bus. The stream stays open across
	// dissolution signals: a dissolved player is back in the queue and their
	// next match result arrives on this same subscription, so no client
	// reconnect logic is required.
	for {
		select {
		case <-ctx.Done():
			// Stream closed (client disconnect) - clean up leaver.
			// TODO(multi-queue): remove from the player's queue once the
			// enrollment path carries the queue id (the queue-scoped bus
			// cannot clean up without it).
			_ = s.bus.RemovePlayer(ctx, "", playerID)
			return s.reportError(span, ctx.Err())
		case event := <-matchChan:
			if event.Dissolved {
				// The match dissolved (e.g. server allocation failed): signal
				// the player and keep waiting — they have been re-enqueued
				// with a fresh wait budget and the next match arrives here.
				err = svr.Send(&matchmakingv1.RequestMatchResponse{
					Update: &matchmakingv1.RequestMatchResponse_MatchDissolved{
						MatchDissolved: &matchmakingv1.MatchDissolved{
							MatchId: event.Match.MatchId,
						},
					},
				})
				if err != nil {
					return s.reportError(span, err)
				}
				continue
			}
			// Match received via subscription - send MatchFound response
			// carrying the allocated server. A zero-value event (the stub
			// subscription ends without delivering) sends the empty result
			// and closes the stream, preserving the enrollment flow's
			// existing behavior.
			match := event.Match
			var players []*matchmakingv1.Player
			for _, p := range match.Parties {
				for _, player := range p {
					players = append(players, &matchmakingv1.Player{
						Id: player.ID,
					})
				}
			}
			var server *matchmakingv1.Server
			if match.Server.Name != "" || match.Server.Address != "" {
				server = &matchmakingv1.Server{
					Name:    match.Server.Name,
					Address: match.Server.Address,
				}
			}

			return svr.Send(&matchmakingv1.RequestMatchResponse{
				Update: &matchmakingv1.RequestMatchResponse_MatchFound{
					MatchFound: &matchmakingv1.MatchFound{
						MatchId: match.MatchId,
						Players: players,
						Server:  server,
					},
				},
			})
		case result := <-resChan:
			var players []*matchmakingv1.Player
			for _, p := range result {
				players = append(players, &matchmakingv1.Player{
					Id: p.ID,
				})
			}

			//TODO we have a match at this point but we should also wait for a server.

			return svr.Send(&matchmakingv1.RequestMatchResponse{
				Update: &matchmakingv1.RequestMatchResponse_MatchFound{
					MatchFound: &matchmakingv1.MatchFound{
						MatchId: uuid.New().String(),
						Players: players,
					},
				},
			})
		}
	}
}

// TODO move this to a common lib and reuse
func (s *MatchmakingService) reportError(span trace.Span, err error) error {
	span.RecordError(err)
	span.SetStatus(otcodes.Error, err.Error())
	return err
}

// extractPlayerID extracts the player identifier from the JWT presented in request metadata.
// It checks the Authorization header for a Bearer token and parses the JWT payload
// for a "player_id" claim. Returns an InvalidArgument status error if no player ID is found.
func extractPlayerID(ctx context.Context) (string, error) {
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return "", status.Error(codes.InvalidArgument, "no metadata in context")
	}

	authValues := md.Get("Authorization")
	if len(authValues) == 0 {
		return "", status.Error(codes.InvalidArgument, "no Authorization header")
	}

	// Expect "Bearer <token>"
	auth := authValues[0]
	const prefix = "Bearer "
	if len(auth) < len(prefix) || auth[:len(prefix)] != prefix {
		return "", status.Error(codes.InvalidArgument, "invalid Authorization format, expected Bearer token")
	}

	tokenStr := auth[len(prefix):]
	token, err := jwt.Parse(tokenStr, func(t *jwt.Token) (interface{}, error) {
		return []byte("secret"), nil // TODO: use proper key validation
	})
	if err != nil {
		return "", status.Errorf(codes.InvalidArgument, "invalid token: %v", err)
	}

	claims, ok := token.Claims.(jwt.MapClaims)
	if !ok {
		return "", status.Error(codes.InvalidArgument, "invalid token claims")
	}

	// Try to extract player_id from claims
	if playerID, ok := claims["player_id"].(string); ok && playerID != "" {
		return playerID, nil
	}
	if playerID, ok := claims["sub"].(string); ok && playerID != "" {
		return playerID, nil
	}

	return "", status.Error(codes.InvalidArgument, "no player identifier found in token")
}
