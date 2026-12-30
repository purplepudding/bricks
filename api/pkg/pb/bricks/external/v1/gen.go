package v1

//go:generate go tool mockgen -source matchmaking/matchmaking_grpc.pb.go -destination matchmaking/mock/matchmaking_grpc.pb.go -package mockexternal
//go:generate go tool mockgen -source allocator/allocator_grpc.pb.go -destination allocator/mock/allocator_grpc.pb.go -package mockexternal
