package proxy

// systemOnePath is the TypeSafe question-answering endpoint. A request is relayed
// unchanged (apart from `model` and the upstream key) to a provider that natively speaks
// the typesafe dialect, and translated for one that speaks a chat dialect: the chat model
// is asked to rate the options of each question, and the answer is built from its ratings
// (see dialect.TypeSafe). There is no streaming and no classifier call, so a complex
// virtual model does not serve this endpoint.
const systemOnePath = "/v1/systemone"
