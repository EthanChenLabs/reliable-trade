package payment

import (
	"errors"
	"strings"

	"github.com/EthanChenLabs/reliable-trade/internal/platform/metrics"
)

// observeCallback 记录回调处理结果：业务结果原样作为 result；验签 / 报文错误为 invalid；其余错误为 error（渠道会重投）。
func observeCallback(kind string, out CallbackOutcome, err error) {
	result := out.Result
	switch {
	case errors.Is(err, ErrInvalidCallback) || errors.Is(err, errInvalidSignature):
		result = "invalid"
	case err != nil:
		result = "error"
	case result == "":
		result = "unknown"
	}
	metrics.PaymentCallbacks.WithLabelValues(strings.ToLower(kind), result).Inc()
}
