import { useEffect, useRef, useState } from 'react';
import { Fingerprint } from 'lucide-react';
import { useTranslation } from 'react-i18next';
import { appPath } from '@/lib/app-path';
import { ensureFreshAccessToken } from '@/lib/auth-session';
import { Button } from '@/components/ui/button';

interface FingerprintResult {
  decision: 'scored' | 'partial' | 'unscorable' | 'not_model';
  candidates: { model: string; display_name: string; probability: number | null }[] | null;
  probability: number | null;
  used_samples: number;
  failed_samples: number;
  bank_built_at: string;
  requested_model: string;
  routed_model?: string;
  tested_at: string;
}

export function PlaygroundFingerprint({ projectId, channelId, model }: { projectId: string; channelId: string; model: string }) {
  const { t, i18n } = useTranslation();
  const [result, setResult] = useState<FingerprintResult | null>(null);
  const [error, setError] = useState('');
  const [running, setRunning] = useState(false);
  const request = useRef<AbortController | null>(null);
  useEffect(() => () => request.current?.abort(), []);

  async function run() {
    if (request.current || !projectId || !channelId || !model) return;
    const controller = new AbortController();
    request.current = controller;
    setResult(null);
    setError('');
    setRunning(true);

    try {
      const token = await ensureFreshAccessToken();
      if (controller.signal.aborted) return;
      if (!token) {
        setError(t('playground.fingerprint.signIn'));
        return;
      }
      const response = await fetch(appPath('/admin/playground/fingerprint'), {
        method: 'POST',
        credentials: 'include',
        headers: {
          Authorization: 'Bearer ' + token,
          'Content-Type': 'application/json',
          'X-Project-ID': projectId,
        },
        body: JSON.stringify({ channel_id: channelId, model }),
        signal: controller.signal,
      });
      if (controller.signal.aborted) return;
      if (!response.ok) {
        const message =
          response.status === 503
            ? t('playground.fingerprint.bankUnavailable')
            : response.status === 403
              ? t('playground.fingerprint.forbidden')
              : response.status === 504
                ? t('playground.fingerprint.timeout')
                : t('playground.fingerprint.failed');
        setError(message);
        return;
      }
      const data = (await response.json()) as FingerprintResult;
      if (!controller.signal.aborted) setResult(data);
    } catch {
      if (!controller.signal.aborted) setError(t('playground.fingerprint.failed'));
    } finally {
      if (request.current === controller) {
        request.current = null;
        if (!controller.signal.aborted) setRunning(false);
      }
    }
  }

  function cancel() {
    request.current?.abort();
    request.current = null;
    setRunning(false);
  }

  return (
    <section className='space-y-2 rounded-lg border p-3 text-xs'>
      <p className='font-semibold'>{t('playground.fingerprint.title')}</p>
      <p className='text-muted-foreground'>{t('playground.fingerprint.help')}</p>
      <div className='flex flex-wrap gap-2'>
        <Button size='sm' variant='outline' onClick={run} disabled={running || !projectId || !channelId || !model}>
          <Fingerprint className='size-4' />
          {t(running ? 'playground.fingerprint.running' : 'playground.fingerprint.run')}
        </Button>
        {running && (
          <Button size='sm' variant='ghost' onClick={cancel}>
            {t('playground.fingerprint.cancel')}
          </Button>
        )}
      </div>
      {error && <p role='alert'>{error}</p>}
      {result && (
        <div className='space-y-1 break-words' role='status'>
          <p>{t('playground.fingerprint.model', { model: result.requested_model })}</p>
          {result.routed_model && result.routed_model !== result.requested_model && (
            <p>{t('playground.fingerprint.routedModel', { model: result.routed_model })}</p>
          )}
          <p>{t('playground.fingerprint.samples', { count: result.used_samples })}</p>
          {result.failed_samples > 0 && <p>{t('playground.fingerprint.failedSamples', { count: result.failed_samples })}</p>}
          {result.decision === 'partial' && <p>{t('playground.fingerprint.partial')}</p>}
          {(result.decision === 'unscorable' || result.decision === 'not_model') && <p>{t('playground.fingerprint.inconclusive')}</p>}
          {result.candidates && result.candidates.length > 0 && (
            <>
              <p>{t('playground.fingerprint.candidates')}</p>
              <ol className='list-decimal space-y-0.5 pl-4'>
                {result.candidates.map((candidate) => (
                  <li key={candidate.model}>
                    {candidate.display_name || candidate.model}
                    {candidate.probability !== null && (
                      <span className='text-muted-foreground'>
                        {' '}
                        {t('playground.fingerprint.candidateProbability', {
                          value: new Intl.NumberFormat(i18n.language, { style: 'percent', maximumFractionDigits: 1 }).format(candidate.probability),
                        })}
                      </span>
                    )}
                  </li>
                ))}
              </ol>
            </>
          )}
          {result.probability !== null && (
            <p>
              {t('playground.fingerprint.probability', {
                value: new Intl.NumberFormat(i18n.language, { style: 'percent', maximumFractionDigits: 1 }).format(result.probability),
              })}
            </p>
          )}
          <p className='text-muted-foreground'>{t('playground.fingerprint.bank', { version: result.bank_built_at })}</p>
          <p className='text-muted-foreground'>{t('playground.fingerprint.testedAt', { time: new Date(result.tested_at).toLocaleString(i18n.language) })}</p>
        </div>
      )}
    </section>
  );
}
