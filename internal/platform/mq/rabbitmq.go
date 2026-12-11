// Package mq 管理 RabbitMQ 连接。
//
// V0.1 只建立连接并用于就绪检查；交换机/队列声明、publisher confirm、
// 重试与死信在 V0.4（Outbox）引入，见计划 §04。
package mq

import (
	"context"
	"errors"
	"fmt"

	amqp "github.com/rabbitmq/amqp091-go"

	"github.com/EthanChenLabs/reliable-trade/internal/platform/config"
)

// Conn 包装一个 AMQP 连接。
type Conn struct {
	conn *amqp.Connection
}

// Dial 建立连接。
func Dial(cfg config.RabbitMQConfig) (*Conn, error) {
	c, err := amqp.DialConfig(cfg.URL, amqp.Config{Properties: amqp.Table{"connection_name": "reliable-trade"}})
	if err != nil {
		return nil, fmt.Errorf("dial rabbitmq: %w", err)
	}
	return &Conn{conn: c}, nil
}

// Ping 检查连接是否可用（打开并关闭一个 channel）。
func (c *Conn) Ping(context.Context) error {
	if c == nil || c.conn == nil || c.conn.IsClosed() {
		return errors.New("rabbitmq connection closed")
	}
	ch, err := c.conn.Channel()
	if err != nil {
		return err
	}
	return ch.Close()
}

// Close 关闭连接。
func (c *Conn) Close() error {
	if c == nil || c.conn == nil || c.conn.IsClosed() {
		return nil
	}
	return c.conn.Close()
}
