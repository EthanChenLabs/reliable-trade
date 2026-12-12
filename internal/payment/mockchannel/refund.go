package mockchannel

import (
	"encoding/json"
	"fmt"
)

// RefundNotification 使用独立退款流水，attempt 从 1 开始，区分多次尝试的失败通知。
type RefundNotification struct {
	RefundNo     string `json:"refund_no"`
	ChannelTxnID string `json:"channel_txn_id"`
	Attempt      int    `json:"attempt"`
	Result       string `json:"result"`
	Amount       int64  `json:"amount"`
	Currency     string `json:"currency"`
}

func EncodeRefund(secret string, n RefundNotification) ([]byte, string) {
	body, _ := json.Marshal(n)
	return body, Sign(secret, body)
}

// SubmitRefund 模拟渠道受理并返回签名通知。相同退款号和尝试序号永远使用相同流水。
func SubmitRefund(secret, refundNo string, attempt int, amount int64, currency, result string) ([]byte, string) {
	return EncodeRefund(secret, RefundNotification{RefundNo: refundNo, Attempt: attempt,
		ChannelTxnID: fmt.Sprintf("MOCK-%s-%d", refundNo, attempt), Amount: amount, Currency: currency, Result: result})
}
