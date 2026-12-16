import * as cdk from 'aws-cdk-lib';
import { Construct } from 'constructs';
import * as lambda from 'aws-cdk-lib/aws-lambda';
import * as s3 from 'aws-cdk-lib/aws-s3';
import * as iam from 'aws-cdk-lib/aws-iam';
import * as ses from 'aws-cdk-lib/aws-ses';
import * as sesActions from 'aws-cdk-lib/aws-ses-actions';
import * as sns from 'aws-cdk-lib/aws-sns';
import * as snsSubscriptions from 'aws-cdk-lib/aws-sns-subscriptions';
import * as s3n from 'aws-cdk-lib/aws-s3-notifications';
import * as cr from 'aws-cdk-lib/custom-resources';
import * as path from 'path';

export interface CommitteeMailStackProps extends cdk.StackProps {
  /** Club mail domain, e.g. eurekacycling.org.au. DNS records are created manually in Cloudflare. */
  domain: string;
  /** App data bucket; the mail-in function reads mailbox config from it. */
  dataBucket: s3.IBucket;
  /** Web app URL, used in links in forwarded mail. */
  appUrl: string;
}

/**
 * Role mailboxes: SES receiving, forwarding and Mail Manager send-as
 * (see EMAIL_FEATURES.md). Deploy at most one per account/region: SES allows
 * one active receipt rule set.
 */
export class CommitteeMailStack extends cdk.Stack {
  constructor(scope: Construct, id: string, props: CommitteeMailStackProps) {
    super(scope, id, props);

    const { domain, dataBucket, appUrl } = props;
    const mailFromDomain = `bounce.${domain}`;

    const mailBucket = new s3.Bucket(this, 'MailBucket', {
      versioned: true,
      removalPolicy: cdk.RemovalPolicy.RETAIN,
      encryption: s3.BucketEncryption.S3_MANAGED,
      enforceSSL: true,
      blockPublicAccess: s3.BlockPublicAccess.BLOCK_ALL,
      lifecycleRules: [
        {
          id: 'retain-7-years',
          expiration: cdk.Duration.days(7 * 365 + 2),
          noncurrentVersionExpiration: cdk.Duration.days(30),
        },
        { id: 'remove-expired-delete-markers', expiredObjectDeleteMarker: true },
        ...['raw/', 'sent-raw/', 'attachments/'].map((prefix) => ({
          id: `archive-${prefix.replace('/', '')}`,
          prefix,
          transitions: [{
            storageClass: s3.StorageClass.GLACIER_INSTANT_RETRIEVAL,
            transitionAfter: cdk.Duration.days(90),
          }],
        })),
        // The mail-in function tags spam and quarantined (virus) objects.
        ...['spam', 'quarantine'].map((status) => ({
          id: `expire-${status}`,
          tagFilters: { status },
          expiration: cdk.Duration.days(30),
        })),
      ],
    });

    const configurationSet = new ses.ConfigurationSet(this, 'MailConfigurationSet', {
      configurationSetName: `${this.stackName}-mail`,
    });

    const domainIdentity = new ses.EmailIdentity(this, 'MailDomainIdentity', {
      identity: ses.Identity.domain(domain),
      mailFromDomain,
      configurationSet,
    });

    const identityArn = this.formatArn({ service: 'ses', resource: 'identity', resourceName: domain });
    const configurationSetArn = this.formatArn({
      service: 'ses',
      resource: 'configuration-set',
      resourceName: configurationSet.configurationSetName,
    });

    const mailInFunction = new lambda.Function(this, 'MailInFunction', {
      runtime: lambda.Runtime.PROVIDED_AL2023,
      handler: 'bootstrap',
      memorySize: 512,
      timeout: cdk.Duration.seconds(60),
      code: lambda.Code.fromAsset(path.join(__dirname, '../../backend'), {
        bundling: {
          image: lambda.Runtime.PROVIDED_AL2023.bundlingImage,
          user: 'root',
          command: [
            'bash', '-c',
            'GOOS=linux GOARCH=amd64 go build -o /asset-output/bootstrap ./cmd/mailin/main.go',
          ],
        },
      }),
      environment: {
        MAIL_BUCKET_NAME: mailBucket.bucketName,
        DATA_BUCKET_NAME: dataBucket.bucketName,
        MAIL_DOMAIN: domain,
        MAIL_FORWARD_FROM: `forwarder@${domain}`,
        MAIL_CONFIGURATION_SET: configurationSet.configurationSetName,
        APP_URL: appUrl,
      },
    });

    mailBucket.grantReadWrite(mailInFunction);
    dataBucket.grantRead(mailInFunction);
    mailInFunction.addToRolePolicy(new iam.PolicyStatement({
      actions: ['ses:SendRawEmail'],
      resources: [identityArn, configurationSetArn],
    }));

    // Inbound: store the raw message, then process it asynchronously.
    const receiptRuleSet = new ses.ReceiptRuleSet(this, 'MailReceiptRuleSet', {
      rules: [{
        recipients: [domain],
        scanEnabled: true,
        tlsPolicy: ses.TlsPolicy.REQUIRE,
        actions: [
          new sesActions.S3({ bucket: mailBucket, objectKeyPrefix: 'raw/' }),
          new sesActions.Lambda({
            function: mailInFunction,
            invocationType: sesActions.LambdaInvocationType.EVENT,
          }),
        ],
      }],
    });

    // CloudFormation cannot activate a receipt rule set; only one can be active
    // per account and region.
    new cr.AwsCustomResource(this, 'ActivateMailReceiptRuleSet', {
      onCreate: {
        service: 'SES',
        action: 'setActiveReceiptRuleSet',
        parameters: { RuleSetName: receiptRuleSet.receiptRuleSetName },
        physicalResourceId: cr.PhysicalResourceId.of('active-receipt-rule-set'),
      },
      onUpdate: {
        service: 'SES',
        action: 'setActiveReceiptRuleSet',
        parameters: { RuleSetName: receiptRuleSet.receiptRuleSetName },
        physicalResourceId: cr.PhysicalResourceId.of('active-receipt-rule-set'),
      },
      onDelete: {
        service: 'SES',
        action: 'setActiveReceiptRuleSet',
        parameters: {},
      },
      policy: cr.AwsCustomResourcePolicy.fromSdkCalls({
        resources: cr.AwsCustomResourcePolicy.ANY_RESOURCE,
      }),
      installLatestAwsSdk: false,
    });

    // Bounces and complaints for forwards, so failing holder addresses are visible.
    const mailEventsTopic = new sns.Topic(this, 'MailEventsTopic');
    configurationSet.addEventDestination('ForwardDeliveryProblems', {
      destination: ses.EventDestination.snsTopic(mailEventsTopic),
      events: [
        ses.EmailSendingEvent.BOUNCE,
        ses.EmailSendingEvent.COMPLAINT,
        ses.EmailSendingEvent.REJECT,
      ],
    });
    mailEventsTopic.addSubscription(new snsSubscriptions.LambdaSubscription(mailInFunction));

    // Send-as: each mailbox gets a Mail Manager authenticated ingress point and
    // rule set (created by backend/tools/mailadmin) that writes a copy to
    // sent-raw/{address}/ and sends it. These are the shared parts.
    mailBucket.addEventNotification(
      s3.EventType.OBJECT_CREATED,
      new s3n.LambdaDestination(mailInFunction),
      { prefix: 'sent-raw/' },
    );

    const mailManagerRole = new iam.Role(this, 'MailManagerRole', {
      assumedBy: new iam.ServicePrincipal('ses.amazonaws.com', {
        conditions: { StringEquals: { 'aws:SourceAccount': this.account } },
      }),
    });
    mailManagerRole.addToPolicy(new iam.PolicyStatement({
      actions: ['s3:PutObject'],
      resources: [mailBucket.arnForObjects('sent-raw/*')],
    }));
    mailManagerRole.addToPolicy(new iam.PolicyStatement({
      actions: ['ses:SendRawEmail'],
      resources: [identityArn, configurationSetArn],
    }));

    const trafficPolicy = new ses.CfnMailManagerTrafficPolicy(this, 'MailSendAsTrafficPolicy', {
      trafficPolicyName: `${this.stackName}-send-as`,
      defaultAction: 'DENY',
      policyStatements: [{
        action: 'ALLOW',
        conditions: [{
          tlsExpression: {
            evaluate: { attribute: 'TLS_PROTOCOL' },
            operator: 'MINIMUM_TLS_VERSION',
            value: 'TLS1_2',
          },
        }],
      }],
    });

    // --- Mail outputs: values for tools/mailadmin and Cloudflare DNS ---
    new cdk.CfnOutput(this, 'MailBucketName', {
      value: mailBucket.bucketName,
      description: 'S3 Bucket for role mailboxes',
    });
    new cdk.CfnOutput(this, 'MailTrafficPolicyId', {
      value: trafficPolicy.attrTrafficPolicyId,
      description: 'Mail Manager traffic policy for send-as ingress points',
    });
    new cdk.CfnOutput(this, 'MailManagerRoleArn', {
      value: mailManagerRole.roleArn,
      description: 'Role used by send-as rule sets',
    });
    domainIdentity.dkimRecords.forEach((record, index) => {
      new cdk.CfnOutput(this, `MailDnsDkim${index + 1}`, {
        value: cdk.Fn.join(' ', [record.name, 'CNAME', record.value]),
        description: 'Cloudflare: CNAME, DNS only (grey cloud)',
      });
    });
    new cdk.CfnOutput(this, 'MailDnsMailFromMx', {
      value: `${mailFromDomain} MX 10 feedback-smtp.${this.region}.amazonses.com`,
      description: 'Cloudflare: MX for the custom MAIL FROM domain',
    });
    new cdk.CfnOutput(this, 'MailDnsMailFromSpf', {
      value: `${mailFromDomain} TXT "v=spf1 include:amazonses.com ~all"`,
      description: 'Cloudflare: SPF for the custom MAIL FROM domain',
    });
    new cdk.CfnOutput(this, 'MailDnsDmarc', {
      value: `_dmarc.${domain} TXT "v=DMARC1; p=none;"`,
      description: 'Cloudflare: DMARC, tighten to quarantine once reports are clean',
    });
    new cdk.CfnOutput(this, 'MailDnsInboundMx', {
      value: `${domain} MX 10 inbound-smtp.${this.region}.amazonaws.com`,
      description: 'Cloudflare: inbound MX. Change this last; it switches mail delivery',
    });
  }
}
