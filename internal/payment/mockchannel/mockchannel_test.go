package mockchannel

import "testing"

func TestSignVerify(t *testing.T) {
	body, sig := Encode("s3cret", PaymentNotification{PaymentNo: "P1", ChannelTxnID: "T1", Result: ResultSuccess, Amount: 100, Currency: "CNY"})
	if !Verify("s3cret", body, sig) {
		t.Fatal("valid signature rejected")
	}
	if Verify("other", body, sig) || Verify("s3cret", append(body, ' '), sig) || Verify("s3cret", body, "zz") {
		t.Fatal("invalid signature accepted")
	}
}
