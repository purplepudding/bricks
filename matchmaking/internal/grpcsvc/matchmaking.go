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
	RequestMatch(ctx context.Context, playerID string) (<-chan []core.Player, error)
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

	// Call the matchmaker interface to persist and enqueue the player
	resChan, err := s.matchmaker.RequestMatch(ctx, playerID)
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

	// Wait for either a match result from the matchmaker or a match notification from the bus
	select {
	case <-ctx.Done():
		// Stream closed (client disconnect) - clean up leaver
		s.bus.RemovePlayer(ctx, playerID)
		return s.reportError(span, ctx.Err())
	case <-matchChan:
		// Match received via NATS subscription - send MatchFound response
		match := <-matchChan
		var players []*matchmakingv1.Player
		for _, p := range match.Parties {
			for _, player := range p {
				players = append(players, &matchmakingv1.Player{
					Id: player.ID,
				})
			}
		}

		return svr.Send(&matchmakingv1.RequestMatchResponse{
			Update: &matchmakingv1.RequestMatchResponse_MatchFound{
				MatchFound: &matchmakingv1.MatchFound{
					MatchId: match.MatchId,
					Players: players,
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
