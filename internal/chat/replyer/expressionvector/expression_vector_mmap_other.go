//go:build !unix && !windows

package expressionvector

import (
	"errors"
	"os"
)

func mmapExpressionVectors(file *os.File, length int) ([]byte, func(), error) {
	return nil, nil, errors.ErrUnsupported
}
