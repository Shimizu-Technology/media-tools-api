import { useEffect, useRef, useState } from 'react';
import { motion } from 'framer-motion';
import { Check } from 'lucide-react';
import { AIContentReportButton } from '../AIContentReportButton';
import { CitationRow } from '../CitationChip';
import { Button } from '../ui/Button';
import { Notice } from '../ui/Field';
import { getSummaryErrorMessage, type AIContentReportTargetType, type Citation, type SummaryEvidence } from '../../lib/api';

export type SummaryView = {
  status: 'none' | 'pending' | 'processing' | 'completed' | 'failed' | 'skipped';
  text: string;
  keyPoints: string[];
  actionItems: string[];
  decisions: string[];
  evidence?: SummaryEvidence;
  errorMessage?: string;
  reportTarget?: { type: AIContentReportTargetType; id: string };
};

/**
 * The summary comes first. While it is being written the section says so,
 * after a reload too, and it keeps waiting however long that takes.
 */
export function SummarySection({ summary, onSummarize, busy, onCitationClick, automaticSummaries, canSummarize = true, isPartialTranscript = false }: {
  summary: SummaryView;
  onSummarize: () => void;
  busy: boolean;
  onCitationClick: (citation: Citation) => void;
  /** The account summarizes new transcripts by itself. */
  automaticSummaries?: boolean;
  canSummarize?: boolean;
  /** True when the underlying audio transcript has missing speech or warnings. */
  isPartialTranscript?: boolean;
}) {
  const pending = summary.status === 'pending' || summary.status === 'processing';
  // Fade the summary in only when it arrives while the page is open.
  const wasPendingRef = useRef(pending);
  const [arrived, setArrived] = useState(false);
  useEffect(() => {
    if (wasPendingRef.current && summary.status === 'completed') queueMicrotask(() => setArrived(true));
    wasPendingRef.current = pending;
  }, [pending, summary.status]);

  const hasSummary = Boolean(summary.text.trim() || summary.keyPoints.length);

  return (
    <section aria-labelledby="summary-heading">
      {/* The tab above already says Summary. */}
      <h2 id="summary-heading" className="sr-only">Summary</h2>
      {pending && (
        <div className="mt-3" role="status" aria-live="polite">
          <p className="text-callout text-text-secondary">{hasSummary ? 'Writing a new summary. The earlier summary is below.' : 'Writing the summary. It appears here when it is ready, even if you leave and come back.'}</p>
          <div className="mt-3 space-y-2.5" aria-hidden="true">
            <div className="h-3.5 w-full animate-pulse rounded-sm bg-fill" />
            <div className="h-3.5 w-11/12 animate-pulse rounded-sm bg-fill" />
            <div className="h-3.5 w-3/4 animate-pulse rounded-sm bg-fill" />
          </div>
        </div>
      )}
      {summary.status === 'failed' && (
        <div className="mt-3">
          <Notice tone="error" action={canSummarize ? <Button variant="plain" onClick={onSummarize} busy={busy}>Try again</Button> : undefined}>
            {getSummaryErrorMessage(summary.errorMessage)}{hasSummary && ' The earlier summary is below.'}
          </Notice>
        </div>
      )}
      {summary.status === 'skipped' && (
        <div className="mt-3">
          <Notice tone="info" action={canSummarize ? <Button variant="plain" onClick={onSummarize} busy={busy}>Summarize</Button> : undefined}>
            {summary.errorMessage?.trim() || (automaticSummaries === false ? 'Automatic summaries are off for this account.' : 'Summary was skipped.')}
            {hasSummary && ' The earlier summary is below.'}
          </Notice>
        </div>
      )}
      {summary.status === 'none' && (
        <div className="mt-2 flex flex-wrap items-center gap-x-3 gap-y-1">
          <p className="text-callout text-text-secondary">{automaticSummaries === false ? 'Automatic summaries are off for this account.' : 'No summary yet.'}</p>
          {canSummarize && <Button variant="plain" className="-ml-4 sm:ml-0" onClick={onSummarize} busy={busy}>Summarize</Button>}
        </div>
      )}
      {hasSummary && (
        <motion.div initial={arrived ? { opacity: 0 } : false} animate={{ opacity: 1 }} transition={{ duration: 0.24, ease: [0.23, 1, 0.32, 1] }}>
          {isPartialTranscript && (
            <div className="mb-3">
              <Notice tone="warning">
                This summary is based on a partial transcript. Speech from missing sections is not reflected below.
              </Notice>
            </div>
          )}
          {summary.text.trim() && (
            <div className="mt-2">
              {summary.text.trim().split(/\n{2,}/).map((paragraph, index) => <p key={index} className="mt-2 max-w-[68ch] text-reading first:mt-0">{paragraph}</p>)}
              <CitationRow citations={summary.evidence?.summary} onClick={onCitationClick} />
            </div>
          )}
          <SummaryList title="Key points" items={summary.keyPoints} citations={summary.evidence?.key_points} onCitationClick={onCitationClick} />
          <SummaryList title="Decisions" items={summary.decisions} citations={summary.evidence?.decisions} onCitationClick={onCitationClick} />
          <SummaryList title="Follow-ups" items={summary.actionItems} citations={summary.evidence?.action_items} onCitationClick={onCitationClick} />
          {summary.reportTarget && <div className="mt-2"><AIContentReportButton targetType={summary.reportTarget.type} targetId={summary.reportTarget.id} label="Report summary" /></div>}
        </motion.div>
      )}
    </section>
  );
}

function SummaryList({ title, items, citations, onCitationClick }: { title: string; items: string[]; citations?: Citation[][]; onCitationClick: (citation: Citation) => void }) {
  if (!items?.length) return null;
  return (
    <div className="mt-5">
      <h3 className="text-meta font-semibold text-text-secondary">{title}</h3>
      <ul className="mt-2 max-w-[68ch] space-y-2">
        {items.map((item, index) => (
          <li key={`${title}-${index}`} className="flex gap-2.5 text-callout">
            <Check className="mt-[3px] h-4 w-4 shrink-0 text-accent-text" aria-hidden="true" />
            <div className="min-w-0">
              {item}
              <CitationRow citations={citations?.[index]} onClick={onCitationClick} />
            </div>
          </li>
        ))}
      </ul>
    </div>
  );
}
