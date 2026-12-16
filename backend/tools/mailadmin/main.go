// mailadmin manages role mailboxes until the admin UI exists.
//
// Usage (from backend/, with AWS credentials for the committee account):
//
//	go run ./tools/mailadmin [flags] config-get
//	go run ./tools/mailadmin [flags] config-put mailboxes.json
//	go run ./tools/mailadmin [flags] smtp-setup treasurer@eurekacycling.org.au
//	go run ./tools/mailadmin [flags] smtp-rotate treasurer@eurekacycling.org.au
//	go run ./tools/mailadmin [flags] smtp-remove treasurer@eurekacycling.org.au
//
// Flags default to environment variables; values come from the
// CommitteeAppsMailProd stack outputs.
package main

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"math/big"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/mailmanager"
	mmtypes "github.com/aws/aws-sdk-go-v2/service/mailmanager/types"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/eureka-cycling/committee-apps/backend/internal/mail"
)

type options struct {
	region          string
	domain          string
	dataBucket      string
	mailBucket      string
	trafficPolicyID string
	roleArn         string
}

type app struct {
	opts options
	data mail.Store
	mm   *mailmanager.Client
}

func main() {
	var opts options
	flag.StringVar(&opts.region, "region", envOr("AWS_REGION", "ap-southeast-2"), "AWS region")
	flag.StringVar(&opts.domain, "domain", envOr("MAIL_DOMAIN", "eurekacycling.org.au"), "mail domain")
	flag.StringVar(&opts.dataBucket, "data-bucket", os.Getenv("DATA_BUCKET_NAME"), "data bucket (stack output DataBucketName)")
	flag.StringVar(&opts.mailBucket, "mail-bucket", os.Getenv("MAIL_BUCKET_NAME"), "mail bucket (stack output MailBucketName)")
	flag.StringVar(&opts.trafficPolicyID, "traffic-policy", os.Getenv("MAIL_TRAFFIC_POLICY_ID"), "Mail Manager traffic policy id (stack output MailTrafficPolicyId)")
	flag.StringVar(&opts.roleArn, "role-arn", os.Getenv("MAIL_MANAGER_ROLE_ARN"), "Mail Manager rule set role (stack output MailManagerRoleArn)")
	flag.Usage = func() {
		fmt.Fprintln(os.Stderr, "usage: mailadmin [flags] config-get | config-put FILE | smtp-setup ADDRESS | smtp-rotate ADDRESS | smtp-remove ADDRESS")
		flag.PrintDefaults()
	}
	flag.Parse()
	args := flag.Args()
	if len(args) == 0 {
		flag.Usage()
		os.Exit(2)
	}

	ctx := context.Background()
	if err := run(ctx, opts, args); err != nil {
		fmt.Fprintln(os.Stderr, "Error:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, opts options, args []string) error {
	if opts.dataBucket == "" {
		return errors.New("-data-bucket is required")
	}
	cfg, err := config.LoadDefaultConfig(ctx, config.WithRegion(opts.region))
	if err != nil {
		return err
	}
	a := &app{
		opts: opts,
		data: &mail.S3Store{Client: s3.NewFromConfig(cfg), Bucket: opts.dataBucket},
		mm:   mailmanager.NewFromConfig(cfg),
	}

	command, rest := args[0], args[1:]
	needArg := func() (string, error) {
		if len(rest) != 1 {
			return "", fmt.Errorf("%s needs one argument", command)
		}
		return rest[0], nil
	}
	switch command {
	case "config-get":
		return a.configGet(ctx)
	case "config-put":
		file, err := needArg()
		if err != nil {
			return err
		}
		return a.configPut(ctx, file)
	case "smtp-setup":
		address, err := needArg()
		if err != nil {
			return err
		}
		return a.smtpSetup(ctx, mail.NormaliseAddress(address))
	case "smtp-rotate":
		address, err := needArg()
		if err != nil {
			return err
		}
		return a.smtpRotate(ctx, mail.NormaliseAddress(address))
	case "smtp-remove":
		address, err := needArg()
		if err != nil {
			return err
		}
		return a.smtpRemove(ctx, mail.NormaliseAddress(address))
	default:
		flag.Usage()
		return fmt.Errorf("unknown command %q", command)
	}
}

func (a *app) loadConfig(ctx context.Context) (*mail.Config, string, error) {
	obj, err := a.data.Get(ctx, mail.ConfigPath)
	if errors.Is(err, mail.ErrNotFound) {
		return &mail.Config{}, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	cfg, err := mail.ParseConfig(obj.Data)
	return cfg, obj.ETag, err
}

// saveConfig refuses to overwrite a config changed since it was read.
func (a *app) saveConfig(ctx context.Context, cfg *mail.Config, etag string) error {
	if err := cfg.Validate(a.opts.domain); err != nil {
		return err
	}
	if cfg.Mailboxes == nil {
		cfg.Mailboxes = []mail.Mailbox{}
	}
	body, err := json.MarshalIndent(cfg.Mailboxes, "", "  ")
	if err != nil {
		return err
	}
	err = a.data.Put(ctx, mail.ConfigPath, append(body, '\n'), mail.PutOptions{
		ContentType: "application/json",
		IfMatch:     etag,
		IfNoneMatch: etag == "",
	})
	if errors.Is(err, mail.ErrPreconditionFailed) {
		return errors.New("mailbox config changed while this command ran; run it again")
	}
	if err != nil {
		return err
	}
	return a.writeHistory(ctx, body)
}

func (a *app) writeHistory(ctx context.Context, body []byte) error {
	user := envOr("USER", "unknown")
	record, err := json.Marshal(map[string]interface{}{
		"changedAt": time.Now().UTC(),
		"changedBy": "mailadmin:" + user,
		"mailboxes": json.RawMessage(body),
	})
	if err != nil {
		return err
	}
	key := fmt.Sprintf("mail/history/%s.json", time.Now().UTC().Format("20060102T150405.000Z"))
	return a.data.Put(ctx, key, record, mail.PutOptions{ContentType: "application/json"})
}

func (a *app) configGet(ctx context.Context) error {
	cfg, _, err := a.loadConfig(ctx)
	if err != nil {
		return err
	}
	body, err := json.MarshalIndent(cfg.Mailboxes, "", "  ")
	if err != nil {
		return err
	}
	fmt.Println(string(body))
	return nil
}

func (a *app) configPut(ctx context.Context, file string) error {
	content, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	next, err := mail.ParseConfig(content)
	if err != nil {
		return err
	}
	current, etag, err := a.loadConfig(ctx)
	if err != nil {
		return err
	}
	// SMTP resource ids are owned by smtp-setup/smtp-remove; keep them even if
	// the edited file was based on an older copy.
	for i := range next.Mailboxes {
		if existing := current.Find(next.Mailboxes[i].Address); existing != nil {
			next.Mailboxes[i].IngressPointID = existing.IngressPointID
			next.Mailboxes[i].RuleSetID = existing.RuleSetID
		}
	}
	for _, mb := range current.Mailboxes {
		if mb.IngressPointID != "" && next.Find(mb.Address) == nil {
			return fmt.Errorf("%s still has an SMTP endpoint; run smtp-remove first", mb.Address)
		}
	}
	if err := a.saveConfig(ctx, next, etag); err != nil {
		return err
	}
	fmt.Printf("Saved %d mailbox(es) to s3://%s/%s\n", len(next.Mailboxes), a.opts.dataBucket, mail.ConfigPath)
	return nil
}

func (a *app) requireMailManagerOptions() error {
	if a.opts.mailBucket == "" || a.opts.trafficPolicyID == "" || a.opts.roleArn == "" {
		return errors.New("-mail-bucket, -traffic-policy and -role-arn are required for SMTP commands")
	}
	return nil
}

func (a *app) smtpSetup(ctx context.Context, address string) error {
	if err := a.requireMailManagerOptions(); err != nil {
		return err
	}
	cfg, etag, err := a.loadConfig(ctx)
	if err != nil {
		return err
	}
	mb := cfg.Find(address)
	if mb == nil {
		return fmt.Errorf("%s is not in the mailbox config; add it with config-put first", address)
	}
	if mb.Address != address {
		return fmt.Errorf("%s is an alias; set up SMTP for %s", address, mb.Address)
	}
	if mb.IngressPointID != "" {
		return fmt.Errorf("%s already has SMTP endpoint %s; use smtp-rotate", address, mb.IngressPointID)
	}

	name := resourceName(address)
	if mb.RuleSetID == "" {
		ruleSet, err := a.mm.CreateRuleSet(ctx, &mailmanager.CreateRuleSetInput{
			RuleSetName: aws.String(name),
			Rules:       sendAsRules(address, a.opts.mailBucket, a.opts.roleArn),
		})
		if err != nil {
			return fmt.Errorf("create rule set: %w", err)
		}
		mb.RuleSetID = aws.ToString(ruleSet.RuleSetId)
		fmt.Printf("Created rule set %s\n", mb.RuleSetID)
		// Save now so a failure below does not orphan the rule set.
		if err := a.saveConfig(ctx, cfg, etag); err != nil {
			return err
		}
		if cfg, etag, err = a.loadConfig(ctx); err != nil {
			return err
		}
		mb = cfg.Find(address)
	}

	password, err := generatePassword()
	if err != nil {
		return err
	}
	ingress, err := a.mm.CreateIngressPoint(ctx, &mailmanager.CreateIngressPointInput{
		IngressPointName: aws.String(name),
		Type:             mmtypes.IngressPointTypeAuth,
		RuleSetId:        aws.String(mb.RuleSetID),
		TrafficPolicyId:  aws.String(a.opts.trafficPolicyID),
		IngressPointConfiguration: &mmtypes.IngressPointConfigurationMemberSmtpPassword{
			Value: password,
		},
	})
	if err != nil {
		return fmt.Errorf("create ingress point: %w", err)
	}
	mb.IngressPointID = aws.ToString(ingress.IngressPointId)
	if err := a.saveConfig(ctx, cfg, etag); err != nil {
		return err
	}
	fmt.Printf("Created ingress point %s, waiting for it to become active...\n", mb.IngressPointID)

	host, err := a.waitActive(ctx, mb.IngressPointID)
	if err != nil {
		return err
	}
	printCredentials(address, mb.DisplayName, host, mb.IngressPointID, password)
	return nil
}

func (a *app) smtpRotate(ctx context.Context, address string) error {
	cfg, _, err := a.loadConfig(ctx)
	if err != nil {
		return err
	}
	mb := cfg.Find(address)
	if mb == nil || mb.IngressPointID == "" {
		return fmt.Errorf("%s has no SMTP endpoint; use smtp-setup", address)
	}
	password, err := generatePassword()
	if err != nil {
		return err
	}
	_, err = a.mm.UpdateIngressPoint(ctx, &mailmanager.UpdateIngressPointInput{
		IngressPointId: aws.String(mb.IngressPointID),
		IngressPointConfiguration: &mmtypes.IngressPointConfigurationMemberSmtpPassword{
			Value: password,
		},
	})
	if err != nil {
		return fmt.Errorf("update ingress point: %w", err)
	}
	host, err := a.waitActive(ctx, mb.IngressPointID)
	if err != nil {
		return err
	}
	fmt.Println("Password rotated; the previous password no longer works.")
	printCredentials(address, mb.DisplayName, host, mb.IngressPointID, password)
	return nil
}

func (a *app) smtpRemove(ctx context.Context, address string) error {
	cfg, etag, err := a.loadConfig(ctx)
	if err != nil {
		return err
	}
	mb := cfg.Find(address)
	if mb == nil {
		return fmt.Errorf("%s is not in the mailbox config", address)
	}
	if mb.IngressPointID != "" {
		if _, err := a.mm.DeleteIngressPoint(ctx, &mailmanager.DeleteIngressPointInput{
			IngressPointId: aws.String(mb.IngressPointID),
		}); err != nil {
			return fmt.Errorf("delete ingress point: %w", err)
		}
		fmt.Printf("Deleted ingress point %s\n", mb.IngressPointID)
		mb.IngressPointID = ""
		if err := a.saveConfig(ctx, cfg, etag); err != nil {
			return err
		}
		if cfg, etag, err = a.loadConfig(ctx); err != nil {
			return err
		}
		mb = cfg.Find(address)
	}
	if mb.RuleSetID != "" {
		// The rule set cannot be deleted until the ingress point is gone.
		var deleteErr error
		for attempt := 0; attempt < 30; attempt++ {
			_, deleteErr = a.mm.DeleteRuleSet(ctx, &mailmanager.DeleteRuleSetInput{RuleSetId: aws.String(mb.RuleSetID)})
			if deleteErr == nil {
				break
			}
			time.Sleep(10 * time.Second)
		}
		if deleteErr != nil {
			return fmt.Errorf("delete rule set %s: %w", mb.RuleSetID, deleteErr)
		}
		fmt.Printf("Deleted rule set %s\n", mb.RuleSetID)
		mb.RuleSetID = ""
		return a.saveConfig(ctx, cfg, etag)
	}
	return nil
}

func (a *app) waitActive(ctx context.Context, id string) (string, error) {
	deadline := time.Now().Add(15 * time.Minute)
	for time.Now().Before(deadline) {
		out, err := a.mm.GetIngressPoint(ctx, &mailmanager.GetIngressPointInput{IngressPointId: aws.String(id)})
		if err != nil {
			return "", err
		}
		switch out.Status {
		case mmtypes.IngressPointStatusActive:
			return aws.ToString(out.ARecord), nil
		case mmtypes.IngressPointStatusFailed:
			return "", fmt.Errorf("ingress point %s failed to provision", id)
		}
		time.Sleep(15 * time.Second)
	}
	return "", fmt.Errorf("ingress point %s not active after 15 minutes; check the SES console", id)
}

// sendAsRules drops mail whose From is not the mailbox address, then archives
// a copy to sent-raw/{address}/ and sends it via SES.
func sendAsRules(address, mailBucket, roleArn string) []mmtypes.Rule {
	fromIsMailbox := &mmtypes.RuleConditionMemberStringExpression{
		Value: mmtypes.RuleStringExpression{
			Evaluate: &mmtypes.RuleStringToEvaluateMemberAttribute{Value: mmtypes.RuleStringEmailAttributeFrom},
			Operator: mmtypes.RuleStringOperatorContains,
			Values:   []string{address},
		},
	}
	return []mmtypes.Rule{
		{
			Name:    aws.String("drop-other-senders"),
			Unless:  []mmtypes.RuleCondition{fromIsMailbox},
			Actions: []mmtypes.RuleAction{&mmtypes.RuleActionMemberDrop{Value: mmtypes.DropAction{}}},
		},
		{
			Name: aws.String("archive-and-send"),
			Actions: []mmtypes.RuleAction{
				&mmtypes.RuleActionMemberWriteToS3{Value: mmtypes.S3Action{
					RoleArn:  aws.String(roleArn),
					S3Bucket: aws.String(mailBucket),
					S3Prefix: aws.String("sent-raw/" + address + "/"),
					// Deliver even if the archive copy fails; the gap is logged by S3.
					ActionFailurePolicy: mmtypes.ActionFailurePolicyContinue,
				}},
				&mmtypes.RuleActionMemberSend{Value: mmtypes.SendAction{
					RoleArn: aws.String(roleArn),
				}},
			},
		},
	}
}

var nameUnsafe = regexp.MustCompile(`[^A-Za-z0-9_-]+`)

func resourceName(address string) string {
	local, _, _ := strings.Cut(address, "@")
	return "eureka-" + strings.Trim(nameUnsafe.ReplaceAllString(local, "-"), "-")
}

const passwordAlphabet = "ABCDEFGHJKLMNPQRSTUVWXYZabcdefghijkmnopqrstuvwxyz23456789"

func generatePassword() (string, error) {
	var b strings.Builder
	limit := big.NewInt(int64(len(passwordAlphabet)))
	for i := 0; i < 32; i++ {
		n, err := rand.Int(rand.Reader, limit)
		if err != nil {
			return "", err
		}
		b.WriteByte(passwordAlphabet[n.Int64()])
	}
	return b.String(), nil
}

func printCredentials(address, displayName, host, username, password string) {
	fmt.Printf(`
SMTP send-as credentials for %s
Give these to the holder once; they are not stored anywhere.

  Name:      %s
  Address:   %s
  Server:    %s
  Port:      587 (STARTTLS)
  Username:  %s
  Password:  %s

Gmail: Settings > Accounts > Send mail as > Add another email address.
Untick "Treat as an alias". Gmail emails a confirmation code to %s,
which is forwarded to the holder.
`, address, displayName, address, host, username, password, address)
}

func envOr(key, fallback string) string {
	if value := os.Getenv(key); value != "" {
		return value
	}
	return fallback
}
