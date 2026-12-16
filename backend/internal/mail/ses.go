package mail

import (
	"context"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ses"
	sestypes "github.com/aws/aws-sdk-go-v2/service/ses/types"
)

// SESSender uses the SES v1 SendRawEmail API, which takes explicit envelope
// destinations. Forwards keep the original To/Cc headers, so the envelope must
// differ from the headers.
type SESSender struct {
	Client           *ses.Client
	ConfigurationSet string
}

func (s *SESSender) SendRaw(ctx context.Context, source string, destinations []string, raw []byte) error {
	input := &ses.SendRawEmailInput{
		Source:       aws.String(source),
		Destinations: destinations,
		RawMessage:   &sestypes.RawMessage{Data: raw},
	}
	if s.ConfigurationSet != "" {
		input.ConfigurationSetName = aws.String(s.ConfigurationSet)
	}
	_, err := s.Client.SendRawEmail(ctx, input)
	return err
}
