package config

var _ Observable = (*Microservice)(nil)

type Microservice struct {
	ServingAddr string `koanf:"servingAddr"`
	// The koanf key is lowercase so the BRICKS_ environment override
	// (which lowercases variable names) matches: the gRPC services and
	// workers set BRICKS_OBSERVABILITYENABLED in their config.env files.
	ObservabilityEnabled bool `koanf:"observabilityenabled"`
}

func (m Microservice) EnableObservability() bool {
	return m.ObservabilityEnabled
}

type Observable interface {
	EnableObservability() bool
}
