// Package embedding exposes the embedded CPU/CUDA ONNX WordPiece embedding engine.
package embedding

import impl "github.com/abhinav054/mentalist/internal/embedding"

type Config = impl.Config
type Engine = impl.Engine

var New = impl.New
var Verify = impl.Verify
var Normalize = impl.Normalize
