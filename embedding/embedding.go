// Package embedding exposes the embedded CPU/CUDA ONNX WordPiece embedding engine.
package embedding

import impl "github.com/abhinav054/mentalist/internal/embedding"

// Config selects local artifacts, preprocessing, CPU/CUDA execution, and resource bounds.
type Config = impl.Config

// Engine is the reusable in-process ONNX embedding provider and bounded vector cache.
type Engine = impl.Engine

var New = impl.New
var Verify = impl.Verify
var Normalize = impl.Normalize
