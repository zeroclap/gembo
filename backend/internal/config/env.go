package config

// Env says where a binary runs. Only GEMBO_ENV sets it.
type Env string

const (
	EnvDev  Env = "dev"  // local development: development values are accepted
	EnvCI   Env = "ci"   // automated runs, held to the same checks as prod
	EnvProd Env = "prod" // production, and what an unset GEMBO_ENV means
)
