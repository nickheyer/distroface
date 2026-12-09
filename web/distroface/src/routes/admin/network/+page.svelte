<script lang="ts">
	import { goto } from '$app/navigation';
	import { resolve } from '$app/paths';
	import { onMount } from 'svelte';
	import { Button } from '$lib/components/ui/button';
	import { Badge } from '$lib/components/ui/badge';
	import { Skeleton } from '$lib/components/ui/skeleton';
	import { Switch } from '$lib/components/ui/switch';
	import { Input } from '$lib/components/ui/input';
	import * as RadioGroup from '$lib/components/ui/radio-group';
	import FormPage from '$lib/components/form-page.svelte';
	import FormField from '$lib/components/form-field.svelte';
	import FormSection from '$lib/components/form-section.svelte';
	import CertMaterialRow from '$lib/components/cert-material-row.svelte';
	import CertUploadPanel from '$lib/components/cert-upload-panel.svelte';
	import AcmeSettings from '$lib/components/acme-settings.svelte';
	import ConfirmDialog from '$lib/components/confirm-dialog.svelte';
	import { CheckCircle, CircleMinus, Loader, RefreshCw, XCircle } from '$lib/icons';
	import { rpcClient, silentCallOptions } from '$lib/api/rpc-client';
	import { authStore } from '$lib/stores/auth.svelte';
	import { Act, errText } from '$lib/act.svelte';
	import {
		certDate,
		certHealth,
		certSourceLabels,
		certStateBadge,
		certHealthVariant
	} from '$lib/cert-utils';
	import { isLocked, patchSettings, systemScope, type SettingsPatch } from '$lib/settings-utils';
	import {
		ACMEChallengeType,
		MTLSMode,
		TLSMode,
		type FieldProvenance,
		type Settings
	} from '$lib/proto/distroface/v1/settings_pb';
	import {
		ACMECheckKind,
		ACMECheckState,
		CertSource,
		CertState,
		TLSScope,
		type GetCertStatusResponse,
		type GetTLSMaterialResponse,
		type VerifyACMEResponse
	} from '$lib/proto/distroface/v1/certificate_pb';

	let eff = $state<Settings | null>(null);
	let prov = $state<FieldProvenance[]>([]);
	let certStatus = $state<GetCertStatusResponse | null>(null);
	let material = $state<GetTLSMaterialResponse | null>(null);
	let loading = $state(true);
	let loadError = $state('');

	let publicHostname = $state('');
	let tlsMode = $state<TLSMode>(TLSMode.TLS_MODE_DUAL);
	let mtlsMode = $state<MTLSMode>(MTLSMode.MTLS_MODE_OFF);
	let primarySource = $state<CertSource>(CertSource.CONFIG);
	let acmeEnabled = $state(false);
	let acmeInheritable = $state(false);
	let acmeModifiable = $state(false);
	let challengePort = $state('');
	let renewMinutes = $state(10);

	const hostAct = new Act();
	const modeAct = new Act();
	const mtlsAct = new Act();
	const primaryAct = new Act();
	const acmeSwitchAct = new Act();
	const acmeInheritAct = new Act();
	const acmeModifyAct = new Act();
	const acmePortAct = new Act();
	const acmeRenewAct = new Act();
	const appCertAct = new Act();
	const requestAct = new Act();
	const verifyAct = new Act();

	let uploadOpen = $state(false);
	let reissueOpen = $state(false);
	let verifyResult = $state<VerifyACMEResponse | null>(null);
	let requestNote = $state('');

	const checkLabels: Record<ACMECheckKind, string> = {
		[ACMECheckKind.ACME_CHECK_KIND_UNSPECIFIED]: 'Check',
		[ACMECheckKind.ACME_CHECK_KIND_SETTINGS]: 'Settings',
		[ACMECheckKind.ACME_CHECK_KIND_DIRECTORY]: 'Directory',
		[ACMECheckKind.ACME_CHECK_KIND_ACCOUNT]: 'Account',
		[ACMECheckKind.ACME_CHECK_KIND_CHALLENGE]: 'Challenge'
	};

	const sourceOptions = [CertSource.CONFIG, CertSource.MANUAL, CertSource.APP_CA, CertSource.ACME];
	const modeOptions: { value: TLSMode; label: string; help: string }[] = [
		{
			value: TLSMode.TLS_MODE_DUAL,
			label: 'TLS and cleartext',
			help: 'Handshakes serve TLS, plain HTTP still answers'
		},
		{
			value: TLSMode.TLS_MODE_HTTPS_ONLY,
			label: 'HTTPS only',
			help: 'Cleartext requests redirect to HTTPS'
		},
		{
			value: TLSMode.TLS_MODE_CLEARTEXT,
			label: 'Cleartext only',
			help: 'Never terminate TLS in app'
		}
	];
	const mtlsOptions: { value: MTLSMode; label: string; help: string }[] = [
		{ value: MTLSMode.MTLS_MODE_OFF, label: 'Off', help: 'No client certificate requested' },
		{
			value: MTLSMode.MTLS_MODE_OPTIONAL,
			label: 'Optional',
			help: 'Verified when presented, identity recorded'
		},
		{
			value: MTLSMode.MTLS_MODE_REQUIRED,
			label: 'Required',
			help: 'Handshake fails without a trusted client cert'
		}
	];
	const primaryHostname = $derived(eff?.server?.publicHostname ?? '');
	const primaryHealth = $derived(certHealth(certStatus?.acmeCert));
	const primaryBadge = $derived(certStateBadge(certStatus?.state));
	// Held by the acme client whatever source serves
	const storedCert = $derived(certStatus?.storedAcmeCert);
	const storedHealth = $derived(certHealth(storedCert));
	const storedUsable = $derived(storedHealth.issued && !storedHealth.expired);
	const dnsChallenge = $derived(
		eff?.acme?.challenge === ACMEChallengeType.ACME_CHALLENGE_TYPE_DNS_01
	);
	const acmeSourceNote = $derived.by(() => {
		if (storedUsable) {
			return acmeEnabled
				? 'Serves the stored ACME certificate and renews it automatically.'
				: 'Serves the stored ACME certificate. Automatic issuance is off, reissue it under ACME certificate before it expires.';
		}
		return acmeEnabled
			? 'No usable certificate is stored yet. The first handshake orders one, or request it under ACME certificate.'
			: 'No usable certificate is stored and automatic issuance is off. Request one under ACME certificate.';
	});

	const acmeSwitchHelp = $derived.by(() => {
		const challenge = eff?.acme?.challenge;
		if (challenge === ACMEChallengeType.ACME_CHALLENGE_TYPE_DNS_01) {
			return 'dns-01 through the DNS provider, no inbound port is needed';
		}
		if (challengePort && challenge !== ACMEChallengeType.ACME_CHALLENGE_TYPE_TLS_ALPN_01) {
			return `http-01 answers on port ${challengePort}, the CA connects to port 80`;
		}
		return 'tls-alpn-01 only, port 443 must reach the main listener';
	});
	// First line carries the state, the rest next steps
	const problemClass = $derived(
		certStatus?.state === CertState.ERROR
			? 'text-destructive'
			: certStatus?.state === CertState.PENDING
				? 'text-warning'
				: 'text-muted-foreground'
	);

	// Pinned fields render disabled with a lock hint
	const locked = (path: string) => isLocked(prov, path);
	const lockHint = (path: string, help: string) =>
		locked(path) ? 'Pinned by the config file' : help;

	function seedForms(s: Settings) {
		publicHostname = s.server?.publicHostname ?? '';
		tlsMode = s.tls?.mode ?? TLSMode.TLS_MODE_DUAL;
		mtlsMode = s.tls?.mtlsMode ?? MTLSMode.MTLS_MODE_OFF;
		primarySource = s.tls?.primarySource || CertSource.CONFIG;
		acmeEnabled = s.acme?.enabled ?? false;
		acmeInheritable = s.acme?.inheritable ?? false;
		acmeModifiable = s.acme?.modifiable ?? false;
		challengePort = s.acme?.challengePort ?? '';
		renewMinutes = s.acme?.renewIntervalMinutes ?? 10;
	}

	async function loadStatus() {
		try {
			certStatus = await rpcClient.certificate.getCertStatus({}, silentCallOptions);
		} catch {
			// Badge hides without status
		}
	}

	// Picks up what the acme sections saved without a reload flash
	async function refresh() {
		try {
			const resp = await rpcClient.settings.getEffectiveSettings(
				{ scope: systemScope },
				silentCallOptions
			);
			eff = resp.settings ?? null;
			prov = resp.provenance;
		} catch {
			// Stale hints until the next load
		}
		await loadStatus();
	}

	async function load() {
		loading = true;
		loadError = '';
		try {
			const resp = await rpcClient.settings.getEffectiveSettings(
				{ scope: systemScope },
				silentCallOptions
			);
			eff = resp.settings ?? null;
			prov = resp.provenance;
			if (eff) seedForms(eff);
			material = await rpcClient.certificate.getTLSMaterial({}, silentCallOptions);
			await loadStatus();
		} catch (err) {
			loadError = errText(err);
		} finally {
			loading = false;
		}
	}

	// Settings apply on interaction, a failed patch reverts the control
	async function apply(act: Act, settings: SettingsPatch, paths: string[]) {
		const ok = await act.run(async () => {
			const res = await patchSettings(systemScope, settings, paths);
			if (res.effective) {
				eff = res.effective;
				prov = res.provenance;
				seedForms(res.effective);
			}
			await loadStatus();
		});
		if (!ok && eff) seedForms(eff);
	}

	function commitPublicHostname() {
		if (publicHostname.trim() === (eff?.server?.publicHostname ?? '')) return;
		apply(hostAct, { server: { publicHostname: publicHostname.trim() } }, [
			'server.public_hostname'
		]);
	}

	function setTlsMode(v: TLSMode) {
		tlsMode = v;
		apply(modeAct, { tls: { mode: v } }, ['tls.mode']);
	}

	function setMtlsMode(v: MTLSMode) {
		mtlsMode = v;
		apply(mtlsAct, { tls: { mtlsMode: v } }, ['tls.mtls_mode']);
	}

	function setPrimarySource(v: CertSource) {
		primarySource = v;
		apply(primaryAct, { tls: { primarySource: v } }, ['tls.primary_source']);
	}

	function setAcmeEnabled(v: boolean) {
		acmeEnabled = v;
		apply(acmeSwitchAct, { acme: { enabled: v } }, ['acme.enabled']);
	}

	function setAcmeInheritable(v: boolean) {
		acmeInheritable = v;
		apply(acmeInheritAct, { acme: { inheritable: v } }, ['acme.inheritable']);
	}

	function setAcmeModifiable(v: boolean) {
		acmeModifiable = v;
		apply(acmeModifyAct, { acme: { modifiable: v } }, ['acme.modifiable']);
	}

	function commitChallengePort() {
		if (challengePort.trim() === (eff?.acme?.challengePort ?? '')) return;
		apply(acmePortAct, { acme: { challengePort: challengePort.trim() } }, ['acme.challenge_port']);
	}

	function commitRenewMinutes() {
		const minutes = Math.round(Number(renewMinutes) || 0);
		if (minutes === (eff?.acme?.renewIntervalMinutes ?? 10)) return;
		apply(acmeRenewAct, { acme: { renewIntervalMinutes: minutes } }, [
			'acme.renew_interval_minutes'
		]);
	}

	// Dry run against the saved settings, orders nothing
	function verifyAcme() {
		verifyResult = null;
		verifyAct.run(async () => {
			verifyResult = await rpcClient.certificate.verifyACME({}, silentCallOptions);
		});
	}

	// Real order, force replaces a current certificate
	function requestCert(force: boolean) {
		reissueOpen = false;
		requestNote = '';
		requestAct.run(async () => {
			const resp = await rpcClient.certificate.issueCertificate({ force }, silentCallOptions);
			requestNote = resp.ordered
				? `Issued, valid until ${certDate(resp.cert)}`
				: `Still current until ${certDate(resp.cert)}, nothing was ordered`;
			await loadStatus();
		});
	}

	async function submitUpload(certPem: string, keyPem: string) {
		await rpcClient.certificate.uploadTLSCertificate(
			{ scope: TLSScope.TLS_SCOPE_APP, certPem, keyPem },
			silentCallOptions
		);
		await load();
	}

	function removeAppCert() {
		appCertAct.run(async () => {
			await rpcClient.certificate.deleteTLSCertificate(
				{ scope: TLSScope.TLS_SCOPE_APP },
				silentCallOptions
			);
			await load();
		});
	}

	onMount(() => {
		if (!authStore.canManageSettings) {
			goto(resolve('/admin'));
			return;
		}
		load();
	});
</script>

{#if loading}
	<div class="space-y-6">
		<Skeleton class="h-52 w-full rounded-lg" />
		<Skeleton class="h-32 w-full rounded-lg" />
		<Skeleton class="h-40 w-full rounded-lg" />
	</div>
{:else if loadError}
	<div class="flex flex-col items-center rounded-lg border bg-card px-6 py-10 text-center">
		<p class="text-sm text-destructive">{loadError}</p>
		<Button variant="outline" size="sm" class="mt-3" onclick={load}>Retry</Button>
	</div>
{:else if eff}
	<FormPage
		level="section"
		title="Network security"
		description="TLS for the primary hostname and the client certificate policy. Changes apply immediately."
	>
		<FormSection title="Server certificate" description="What the primary hostname serves.">
			<FormField
				label="Public hostname"
				id="public-hostname"
				help={lockHint(
					'server.public_hostname',
					'Host or host:port as clients reach this instance, a DNS name for ACME'
				)}
				tag={hostAct.tag}
				error={hostAct.error}
			>
				<Input
					id="public-hostname"
					bind:value={publicHostname}
					class="font-mono"
					placeholder="registry.example.com"
					disabled={hostAct.busy || locked('server.public_hostname')}
					onblur={commitPublicHostname}
					onkeydown={(e) => {
						if (e.key === 'Enter') commitPublicHostname();
					}}
				/>
			</FormField>

			<div class="flex items-start justify-between gap-4 rounded-lg border px-4 py-3">
				<div class="min-w-0 space-y-1">
					<code class="code-inline block w-fit">{primaryHostname || '-'}</code>
					{#each certStatus?.problems ?? [] as line, i (i)}
						<p class="text-xs {i === 0 ? problemClass : 'text-muted-foreground'}">{line}</p>
					{/each}
				</div>
				{#if primaryHealth.issued}
					<Badge
						variant={certHealthVariant(primaryHealth.tone)}
						class="shrink-0"
						title={certDate(certStatus?.acmeCert)}
					>
						{primaryHealth.label}
					</Badge>
				{:else if primaryBadge}
					<Badge variant={primaryBadge.variant} class="shrink-0">{primaryBadge.label}</Badge>
				{/if}
			</div>

			<FormField
				label="Listener mode"
				help={lockHint('tls.mode', 'Applies live to the primary hostname')}
				tag={modeAct.tag}
				error={modeAct.error}
			>
				<RadioGroup.Root
					value={String(tlsMode)}
					onValueChange={(v) => setTlsMode(Number(v) as TLSMode)}
					disabled={modeAct.busy || locked('tls.mode')}
					class="gap-0 divide-y"
				>
					{#each modeOptions as option (option.value)}
						<div class="py-2.5 first:pt-1 last:pb-1">
							<label class="flex cursor-pointer items-center gap-2.5" for="mode-{option.value}">
								<RadioGroup.Item value={String(option.value)} id="mode-{option.value}" />
								<span class="text-sm">{option.label}</span>
								<span class="text-xs text-muted-foreground">{option.help}</span>
							</label>
						</div>
					{/each}
				</RadioGroup.Root>
			</FormField>

			<FormField
				label="Certificate source"
				help={lockHint('tls.primary_source', '')}
				tag={primaryAct.tag}
				error={primaryAct.error}
			>
				<RadioGroup.Root
					value={String(primarySource)}
					onValueChange={(v) => setPrimarySource(Number(v) as CertSource)}
					disabled={primaryAct.busy || locked('tls.primary_source')}
					class="gap-0 divide-y"
				>
					{#each sourceOptions as option (option)}
						<div class="py-2.5 first:pt-1 last:pb-1">
							<label class="flex cursor-pointer items-center gap-2.5" for="src-{option}">
								<RadioGroup.Item value={String(option)} id="src-{option}" />
								<span class="text-sm">{certSourceLabels[option]}</span>
							</label>
							{#if primarySource === option}
								<div class="mt-2 ml-7 space-y-3">
									{#if option === CertSource.MANUAL}
										<CertMaterialRow
											title="Server certificate"
											empty="PEM pair covering {primaryHostname || 'the primary hostname'}"
											material={material?.appCert}
											busy={appCertAct.busy}
											error={appCertAct.error}
											onUpload={() => (uploadOpen = true)}
											onRemove={removeAppCert}
										/>
										<CertUploadPanel
											bind:open={uploadOpen}
											title="Upload server certificate"
											onSubmit={submitUpload}
										/>
									{:else if option === CertSource.APP_CA}
										{#if material?.appCa}
											<p class="text-sm text-muted-foreground">
												Serves leaves minted from the instance CA, clients must trust its chain.
											</p>
										{:else}
											<p class="text-sm text-warning">
												No instance CA yet, generate one on the
												<a href={resolve('/admin/pki')} class="link">Certificate authority</a> page.
											</p>
										{/if}
									{:else if option === CertSource.ACME}
										<p
											class="text-sm {storedUsable || acmeEnabled
												? 'text-muted-foreground'
												: 'text-warning'}"
										>
											{acmeSourceNote}
										</p>
									{/if}
								</div>
							{/if}
						</div>
					{/each}
				</RadioGroup.Root>
			</FormField>
		</FormSection>

		<FormSection
			title="ACME client"
			description="Certificates from an external CA. HTTP-01 and TLS-ALPN-01 need the CA to reach the public hostname on port 80 or 443, DNS-01 needs neither. Automatic issuance is optional, certificates can also be requested by hand below."
		>
			<FormField
				label="Automatic issuance"
				layout="toggle"
				help={lockHint('acme.enabled', acmeSwitchHelp)}
				tag={acmeSwitchAct.tag}
				error={acmeSwitchAct.error}
			>
				<Switch
					checked={acmeEnabled}
					disabled={acmeSwitchAct.busy || locked('acme.enabled')}
					onCheckedChange={setAcmeEnabled}
				/>
			</FormField>
			<div class="form-subfields">
				<FormField
					label="Challenge port"
					id="acme-port"
					layout="inline"
					help={lockHint('acme.challenge_port', 'Cleartext http-01 listener, empty disables')}
					tag={acmePortAct.tag}
					error={acmePortAct.error}
				>
					<Input
						id="acme-port"
						bind:value={challengePort}
						class="w-28 font-mono"
						placeholder="80"
						disabled={acmePortAct.busy || locked('acme.challenge_port')}
						onblur={commitChallengePort}
						onkeydown={(e) => {
							if (e.key === 'Enter') commitChallengePort();
						}}
					/>
				</FormField>
				<FormField
					label="Renewal check"
					id="acme-renew"
					layout="inline"
					help={lockHint(
						'acme.renew_interval_minutes',
						'Minutes between sweeps that order missing certificates and renew due ones'
					)}
					tag={acmeRenewAct.tag}
					error={acmeRenewAct.error}
				>
					<Input
						id="acme-renew"
						type="number"
						min={1}
						bind:value={renewMinutes}
						class="w-28 font-mono"
						disabled={acmeRenewAct.busy || locked('acme.renew_interval_minutes')}
						onblur={commitRenewMinutes}
						onkeydown={(e) => {
							if (e.key === 'Enter') commitRenewMinutes();
						}}
					/>
				</FormField>
			</div>
			<FormField
				label="Inheritable"
				layout="toggle"
				help={lockHint(
					'acme.inheritable',
					'Organizations and portals with no ACME settings of their own order with the account, challenge and DNS provider below'
				)}
				tag={acmeInheritAct.tag}
				error={acmeInheritAct.error}
			>
				<Switch
					checked={acmeInheritable}
					disabled={acmeInheritAct.busy || locked('acme.inheritable')}
					onCheckedChange={setAcmeInheritable}
				/>
			</FormField>
			<FormField
				label="Modifiable"
				layout="toggle"
				help={lockHint(
					'acme.modifiable',
					acmeInheritable
						? 'They may set single values over the inherited ones, such as the email or the DNS zone, off makes one value of their own replace the inherited configuration whole'
						: 'Applies once the configuration is inheritable'
				)}
				tag={acmeModifyAct.tag}
				error={acmeModifyAct.error}
			>
				<Switch
					checked={acmeModifiable}
					disabled={acmeModifyAct.busy || locked('acme.modifiable')}
					onCheckedChange={setAcmeModifiable}
				/>
			</FormField>
		</FormSection>

		<AcmeSettings scope={systemScope} onsaved={refresh} />

		<FormSection
			title="ACME certificate"
			description="Checks the saved ACME configuration and orders a certificate for the primary hostname into the store. Neither needs ACME as the certificate source or automatic issuance. A stored certificate is served once ACME is the source."
		>
			<div class="flex items-start justify-between gap-4 rounded-lg border px-4 py-3">
				<div class="min-w-0 space-y-1">
					<code class="code-inline block w-fit">{primaryHostname || '-'}</code>
					<p class="text-xs text-muted-foreground">
						{#if storedCert}
							Stored certificate from {storedCert.issuer || 'the CA'}, valid until
							{certDate(storedCert)}{primarySource === CertSource.ACME
								? ''
								: ', not served while another source is selected'}
						{:else}
							No ACME certificate is stored for this hostname
						{/if}
					</p>
				</div>
				{#if storedHealth.issued}
					<Badge variant={certHealthVariant(storedHealth.tone)} class="shrink-0">
						{storedHealth.label}
					</Badge>
				{/if}
			</div>

			{#if verifyResult}
				<ul class="space-y-2.5 rounded-lg border px-4 py-3">
					{#each verifyResult.checks as check (check.kind)}
						<li class="flex items-start gap-2.5">
							{#if check.state === ACMECheckState.ACME_CHECK_STATE_PASSED}
								<CheckCircle class="mt-0.5 size-4 shrink-0 text-success" />
							{:else if check.state === ACMECheckState.ACME_CHECK_STATE_FAILED}
								<XCircle class="mt-0.5 size-4 shrink-0 text-destructive" />
							{:else}
								<CircleMinus class="mt-0.5 size-4 shrink-0 text-muted-foreground" />
							{/if}
							<div class="min-w-0">
								<p class="text-sm">
									{checkLabels[check.kind]}
									{#if check.state === ACMECheckState.ACME_CHECK_STATE_SKIPPED}
										<span class="text-xs text-muted-foreground">not checked</span>
									{/if}
								</p>
								<p class="text-xs wrap-break-word text-muted-foreground">{check.detail}</p>
							</div>
						</li>
					{/each}
				</ul>
			{/if}

			{#snippet footer()}
				<Button variant="outline" disabled={verifyAct.busy || requestAct.busy} onclick={verifyAcme}>
					{#if verifyAct.busy}
						<Loader class="animate-spin" />
					{/if}
					Verify configuration
				</Button>
				<Button
					variant="outline"
					disabled={verifyAct.busy || requestAct.busy}
					onclick={() => (storedUsable ? (reissueOpen = true) : requestCert(false))}
				>
					{#if requestAct.busy}
						<Loader class="animate-spin" />
					{/if}
					{storedUsable ? 'Reissue certificate' : 'Request certificate'}
				</Button>
				{#if verifyAct.busy}
					<p class="text-sm text-muted-foreground">
						{dnsChallenge
							? 'Publishing a test record, this can take a few minutes'
							: 'Checking the directory'}
					</p>
				{:else if requestAct.busy}
					<p class="text-sm text-muted-foreground">Waiting for the CA, up to five minutes</p>
				{:else if requestAct.error}
					<p class="text-sm text-destructive">{requestAct.error}</p>
				{:else if verifyAct.error}
					<p class="text-sm text-destructive">{verifyAct.error}</p>
				{:else if requestNote}
					<p class="text-sm text-success">{requestNote}</p>
				{:else if verifyResult}
					<p class="text-sm {verifyResult.ok ? 'text-success' : 'text-destructive'}">
						{verifyResult.ok ? 'No problems found' : 'Verification found problems'}
					</p>
				{/if}
			{/snippet}
		</FormSection>

		<ConfirmDialog
			bind:open={reissueOpen}
			title="Reissue the certificate?"
			confirmLabel="Order a replacement"
			variant="default"
			icon={RefreshCw}
			onConfirm={() => requestCert(true)}
		>
			{#snippet description()}
				A certificate valid until {certDate(storedCert)} is already stored
			{/snippet}
		</ConfirmDialog>

		<FormSection
			title="Mutual TLS"
			description="Require client certificates issued by this instance."
		>
			<FormField
				label="Client certificate policy"
				help={lockHint('tls.mtls_mode', 'Applies to the primary hostname, portals can override')}
				tag={mtlsAct.tag}
				error={mtlsAct.error}
			>
				<RadioGroup.Root
					value={String(mtlsMode)}
					onValueChange={(v) => setMtlsMode(Number(v) as MTLSMode)}
					disabled={mtlsAct.busy || locked('tls.mtls_mode')}
					class="gap-0 divide-y"
				>
					{#each mtlsOptions as option (option.value)}
						<div class="py-2.5 first:pt-1 last:pb-1">
							<label class="flex cursor-pointer items-center gap-2.5" for="mtls-{option.value}">
								<RadioGroup.Item value={String(option.value)} id="mtls-{option.value}" />
								<span class="text-sm">{option.label}</span>
								<span class="text-xs text-muted-foreground">{option.help}</span>
							</label>
						</div>
					{/each}
				</RadioGroup.Root>
				{#if mtlsMode !== MTLSMode.MTLS_MODE_OFF && !material?.appCa}
					<p class="text-sm text-warning">
						Generate the instance CA on the
						<a href={resolve('/admin/pki')} class="link">Certificate authority</a>
						page so client certificates can be verified.
					</p>
				{:else if mtlsMode === MTLSMode.MTLS_MODE_REQUIRED}
					<p class="text-sm text-muted-foreground">
						Clients need a certificate issued by this instance's CA, sign one from a CSR or an
						organization CA.
					</p>
				{/if}
			</FormField>
		</FormSection>
	</FormPage>
{/if}
