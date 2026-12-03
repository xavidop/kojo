package app

import "os"

// otlpEnv reports whether the standard OpenTelemetry variables name an
// endpoint.
func otlpEnv() bool {
	return os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT") != "" || os.Getenv("OTEL_EXPORTER_OTLP_TRACES_ENDPOINT") != ""
}
