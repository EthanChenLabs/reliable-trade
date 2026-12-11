// Package mockchannel 是模拟支付渠道的协议：回调报文格式与 HMAC-SHA256 签名。
//
// 真实渠道（支付宝、微信、Stripe 等）都采用"异步通知 + 签名 + 至少一次投递"模型，本包按同样的模型模拟：
//   - 渠道对原始请求体计算 HMAC-SHA256，十六进制放在 X-Mock-Signature 头；
//   - 同一笔渠道流水（channel_txn_id）可能被重复投递，也可能乱序；
//   - 接收方返回 2xx 才视为送达，否则渠道会重试。
package mockchannel

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
)

// Channel 是写入 payments.channel / payment_callbacks.channel 的渠道名。
const Channel = "MOCK"

// SignatureHeader 是签名所在的请求头。
const SignatureHeader = "X-Mock-Signature"

// 回调中的支付结果。
const (
	ResultSuccess = "SUCCESS"
	ResultFailed  = "FAILED"
)

// PaymentNotification 是支付结果通知的报文。
type PaymentNotification struct {
	PaymentNo    string `json:"payment_no"`
	ChannelTxnID string `json:"channel_txn_id"`
	Result       string `json:"result"` // SUCCESS / FAILED
	Amount       int64  `json:"amount"`
	Currency     string `json:"currency"`
}

// Sign 计算请求体签名。
func Sign(secret string, body []byte) string {
	h := hmac.New(sha256.New, []byte(secret))
	h.Write(body)
	return hex.EncodeToString(h.Sum(nil))
}

// Verify 以常数时间比较签名。
func Verify(secret string, body []byte, sig string) bool {
	want, err := hex.DecodeString(sig)
	if err != nil {
		return false
	}
	h := hmac.New(sha256.New, []byte(secret))
	h.Write(body)
	return hmac.Equal(want, h.Sum(nil))
}

// Encode 序列化通知并签名，供模拟渠道（cmd/devtool、测试）发送。
func Encode(secret string, n PaymentNotification) (body []byte, signature string) {
	body, _ = json.Marshal(n)
	return body, Sign(secret, body)
}
