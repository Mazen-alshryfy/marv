package proxy

// systemOnePath is the TypeSafe question-answering endpoint. marv serves it as same-dialect
// passthrough only: a request is relayed unchanged (apart from `model` and the upstream key)
// to a provider that natively speaks the typesafe dialect, and to no other. There is no
// translation to or from the chat dialects, no streaming, and no classifier call: a complex
// virtual model named on this endpoint resolves to its catch_all.
const systemOnePath = "/v1/systemone"
