package certs

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	r53 "github.com/aws/aws-sdk-go-v2/service/route53"
	"github.com/libdns/libdns"
	"github.com/libdns/route53"
	"github.com/nickheyer/distroface/internal/settings"
	v1 "github.com/nickheyer/distroface/pkg/proto/distroface/v1"
)

// Signing region when settings and environment name none
const route53DefaultRegion = "us-east-1"

// Floor on waiting for aws nameservers to sync
const route53SyncWait = 2 * time.Minute

// Publishes through one upstream client per hosted zone
type route53DNS struct {
	cfg     aws.Config
	keyID   string
	secret  string
	zoneID  string // Pinned zone, empty resolves by name
	log     *slog.Logger
	maxWait time.Duration

	mu    sync.Mutex
	zones map[string]*route53.Provider
}

// Stored keys win, otherwise the aws environment signs
func route53Provider(dns *v1.ACMEDNSSettings, instanceAWS bool) (*route53DNS, error) {
	keyID, secret := strings.TrimSpace(dns.GetAccessKeyId()), strings.TrimSpace(dns.GetSecretAccessKey())
	if (keyID == "") != (secret == "") {
		return nil, fmt.Errorf("route53 dns needs both the access key id and the secret access key, or neither to use the aws environment")
	}
	if keyID == "" && !instanceAWS {
		return nil, fmt.Errorf("route53 dns at this scope has no access key, it uses the aws environment of the instance only while the instance has acme.inheritable and acme.modifiable on")
	}
	opts := []func(*config.LoadOptions) error{config.WithDefaultRegion(route53DefaultRegion)}
	if region := strings.TrimSpace(dns.GetRegion()); region != "" {
		opts = append(opts, config.WithRegion(region))
	}
	if keyID != "" {
		opts = append(opts, config.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(keyID, secret, "")))
	}
	// Upstream client exits the process on an unloadable environment
	cfg, err := config.LoadDefaultConfig(context.Background(), opts...)
	if err != nil {
		return nil, fmt.Errorf("the aws environment for route53 dns does not load: %w", err)
	}
	return &route53DNS{
		cfg:     cfg,
		keyID:   keyID,
		secret:  secret,
		zoneID:  settings.Route53ZoneID(dns.GetHostedZoneId()),
		maxWait: route53SyncWait,
		zones:   map[string]*route53.Provider{},
	}, nil
}

// Public zone wins a shared name, ties need the id
func (d *route53DNS) hostedZone(ctx context.Context, zone string) (string, error) {
	if d.zoneID != "" {
		return d.zoneID, nil
	}
	name := strings.TrimSuffix(zone, ".") + "."
	out, err := r53.NewFromConfig(d.cfg).ListHostedZonesByName(ctx, &r53.ListHostedZonesByNameInput{DNSName: aws.String(name)})
	if err != nil {
		return "", fmt.Errorf("looking up the route53 hosted zone for %s: %w", name, err)
	}
	var public, private []string
	for _, z := range out.HostedZones {
		if !strings.EqualFold(aws.ToString(z.Name), name) {
			continue
		}
		id := settings.Route53ZoneID(aws.ToString(z.Id))
		if z.Config != nil && z.Config.PrivateZone {
			private = append(private, id)
		} else {
			public = append(public, id)
		}
	}
	switch {
	case len(public) == 1:
		return public[0], nil
	case len(public) == 0 && len(private) == 1:
		return private[0], nil
	case len(public)+len(private) == 0:
		return "", fmt.Errorf("these aws credentials see no route53 hosted zone named %s, set the hosted zone id or use credentials of the account that owns it", name)
	}
	return "", fmt.Errorf("route53 has %d public and %d private hosted zones named %s, set the hosted zone id to pick one", len(public), len(private), name)
}

func (d *route53DNS) client(ctx context.Context, zone string) (*route53.Provider, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if p, ok := d.zones[zone]; ok {
		return p, nil
	}
	id, err := d.hostedZone(ctx, zone)
	if err != nil {
		return nil, err
	}
	p := &route53.Provider{
		Region:                  d.cfg.Region,
		AccessKeyId:             d.keyID,
		SecretAccessKey:         d.secret,
		HostedZoneID:            id,
		WaitForRoute53Sync:      true,
		SkipRoute53SyncOnDelete: true,
		Route53MaxWait:          d.maxWait,
		Logger:                  d.log,
	}
	d.zones[zone] = p
	return p, nil
}

func (d *route53DNS) AppendRecords(ctx context.Context, zone string, recs []libdns.Record) ([]libdns.Record, error) {
	p, err := d.client(ctx, zone)
	if err != nil {
		return nil, err
	}
	return p.AppendRecords(ctx, zone, recs)
}

func (d *route53DNS) DeleteRecords(ctx context.Context, zone string, recs []libdns.Record) ([]libdns.Record, error) {
	p, err := d.client(ctx, zone)
	if err != nil {
		return nil, err
	}
	return p.DeleteRecords(ctx, zone, recs)
}
