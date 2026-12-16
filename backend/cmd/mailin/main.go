package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"strings"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/ses"
	"github.com/eureka-cycling/committee-apps/backend/internal/mail"
)

var ingester *mail.Ingester

func init() {
	cfg, err := config.LoadDefaultConfig(context.Background())
	if err != nil {
		panic(err)
	}
	s3Client := s3.NewFromConfig(cfg)
	domain := os.Getenv("MAIL_DOMAIN")
	forwardFrom := os.Getenv("MAIL_FORWARD_FROM")
	if forwardFrom == "" {
		forwardFrom = "forwarder@" + domain
	}
	ingester = &mail.Ingester{
		Mail: &mail.S3Store{Client: s3Client, Bucket: os.Getenv("MAIL_BUCKET_NAME")},
		Data: &mail.S3Store{Client: s3Client, Bucket: os.Getenv("DATA_BUCKET_NAME")},
		Sender: &mail.SESSender{
			Client:           ses.NewFromConfig(cfg),
			ConfigurationSet: os.Getenv("MAIL_CONFIGURATION_SET"),
		},
		Domain:      domain,
		ForwardFrom: forwardFrom,
		AppURL:      os.Getenv("APP_URL"),
	}
}

// The function receives three event types: SES receipt actions (inbound),
// S3 notifications for sent-raw/ (mail sent via SMTP send-as) and SNS
// notifications for SES bounces and complaints.
func handleEvent(ctx context.Context, payload json.RawMessage) error {
	source, err := eventSource(payload)
	if err != nil {
		return err
	}
	switch source {
	case "aws:ses":
		var event events.SimpleEmailEvent
		if err := json.Unmarshal(payload, &event); err != nil {
			return err
		}
		return handleSES(ctx, event)
	case "aws:s3":
		var event events.S3Event
		if err := json.Unmarshal(payload, &event); err != nil {
			return err
		}
		return handleS3(ctx, event)
	case "aws:sns":
		var event events.SNSEvent
		if err := json.Unmarshal(payload, &event); err != nil {
			return err
		}
		return handleSNS(ctx, event)
	default:
		return fmt.Errorf("unsupported event source %q", source)
	}
}

func handleSES(ctx context.Context, event events.SimpleEmailEvent) error {
	for _, record := range event.Records {
		receipt := record.SES.Receipt
		err := ingester.HandleInbound(ctx, mail.Inbound{
			RawKey:     rawPrefix + record.SES.Mail.MessageID,
			Recipients: receipt.Recipients,
			Verdicts: mail.Verdicts{
				Spam:        receipt.SpamVerdict.Status,
				Virus:       receipt.VirusVerdict.Status,
				SPF:         receipt.SPFVerdict.Status,
				DKIM:        receipt.DKIMVerdict.Status,
				DMARC:       receipt.DMARCVerdict.Status,
				DMARCPolicy: receipt.DMARCPolicy,
			},
			ReceivedAt: receipt.Timestamp,
		})
		if err != nil {
			return err
		}
	}
	return nil
}

func eventSource(payload json.RawMessage) (string, error) {
	var probe struct {
		Records []struct {
			EventSource    string `json:"eventSource"`
			SNSEventSource string `json:"EventSource"`
		} `json:"Records"`
	}
	if err := json.Unmarshal(payload, &probe); err != nil {
		return "", fmt.Errorf("unrecognised event: %w", err)
	}
	if len(probe.Records) == 0 {
		return "", fmt.Errorf("event has no records")
	}
	if probe.Records[0].EventSource != "" {
		return probe.Records[0].EventSource, nil
	}
	return probe.Records[0].SNSEventSource, nil
}

// rawPrefix must match the SES receipt rule S3 action prefix in the CDK stack.
const rawPrefix = "raw/"

func handleS3(ctx context.Context, event events.S3Event) error {
	for _, record := range event.Records {
		key, err := url.QueryUnescape(record.S3.Object.Key)
		if err != nil {
			return fmt.Errorf("decode key %q: %w", record.S3.Object.Key, err)
		}
		if !strings.HasPrefix(key, "sent-raw/") {
			fmt.Printf("Ignoring S3 object %s\n", key)
			continue
		}
		if err := ingester.HandleSent(ctx, key, record.EventTime); err != nil {
			return err
		}
	}
	return nil
}

func handleSNS(ctx context.Context, event events.SNSEvent) error {
	for _, record := range event.Records {
		if err := ingester.HandleSendEvent(ctx, record.SNS.Message, record.SNS.Timestamp); err != nil {
			return err
		}
	}
	return nil
}

func main() {
	lambda.Start(handleEvent)
}
