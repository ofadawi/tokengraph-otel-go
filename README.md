# TokenGraph OpenTelemetry for Go

This module uses the Go standard library and requires Go 1.23 or later.
The release module path is `github.com/ofadawi/tokengraph-otel-go`.

```go
// Use your own bound caller and select only one response's native usage.
sdk := tokengraph.SDK{
    Enabled: os.Getenv("TOKENGRAPH_SDK_ENABLED") == "true",
}
if sdk.Enabled {
    emit, err := tokengraph.HTTPExporter(os.Getenv("TOKENGRAPH_OTLP_TRACES_ENDPOINT"), os.Getenv("TOKENGRAPH_WORKSPACE_TOKEN"))
    if err != nil {
        return err
    }
    sdk.Emit = emit
}
response, err := tokengraph.Observe(ctx, sdk, tokengraph.Context{
    Route: "openai", Model: "gpt-4.1-mini", Service: "checkout",
    Region: "global", Routing: "global", Tier: "standard",
}, existingCall, selectUsage)
```

The selector returns a `Completion` with provider-native counters in the
`Usage` map. For exact JSON integer fields use `json.Decoder.UseNumber()`.
Routes, text/non-streaming usage and optional trace parent context follow the
other TokenGraph SDKs. The single-POST HTTP exporter accepts secure
token destinations or an anonymous loopback Collector. It uses a 1.5-second
client deadline. Use a bounded local queue emitter if needed. Export failures
leave the provider result intact.
