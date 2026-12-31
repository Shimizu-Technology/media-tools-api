import { Link } from 'react-router-dom';
import { SupportCard } from '../components/legal/SupportCard';

/** Provides public troubleshooting, safety-reporting, privacy, and recording guidance. */
export function SupportPage() {
  return (
    <main className="mx-auto max-w-[60ch] px-4 py-10 text-body leading-7 sm:px-6 sm:py-16 [&_a]:text-accent-text">
      <div>
        <h1 className="text-large-title">Help, safety, and account support</h1>
        <p className="mt-4">Email <a href="mailto:support@shimizu-technology.com" className="font-semibold underline" style={{ color: 'var(--color-accent-text)' }}>support@shimizu-technology.com</a>. Include the device, app version, what you were doing, and any visible error. Do not email passwords, API keys, private recordings, or full transcripts.</p>
      </div>

      <div className="mt-10 space-y-9">
        <SupportCard title="Recording or upload problem">
          Keep the saved-on-device recording until support is complete. Export a copy before discarding it. For a failed transcription, include the file type, approximate duration, and the error message—not the media itself unless support specifically requests a secure transfer.
        </SupportCard>
        <SupportCard title="Report harmful or inappropriate AI output">
          Use <strong style={{ color: 'var(--color-text)' }}>Report response</strong> in AI chat or <strong style={{ color: 'var(--color-text)' }}>Report summary</strong> beside a generated summary. The in-app report sends the selected AI output, category, and optional note for review without attaching a separate source recording, transcript, or document. You can also email support about a safety concern, but the in-app report is the fastest way to identify the exact output.
        </SupportCard>
        <SupportCard title="Paragraph layout and monthly AI limits">
          Readable paragraph layout runs on our server without sending text to an AI provider or counting against your monthly AI limit. Every spoken word is preserved unchanged. If an older recording was previously skipped under an AI limit, open its Transcript tab and choose <strong style={{ color: 'var(--color-text)' }}>Tidy into paragraphs</strong> to format it now.
        </SupportCard>
        <SupportCard title="Privacy or account request">
          Review the <Link to="/privacy" className="underline" style={{ color: 'var(--color-accent-text)' }}>Privacy Policy</Link>, manage AI permission in Settings, or follow the public <Link to="/delete-account" className="underline" style={{ color: 'var(--color-accent-text)' }}>account deletion instructions</Link>. Account deletion does not require contacting support.
        </SupportCard>
        <SupportCard title="Recording responsibility">
          Only record or upload content when you have the necessary rights and permission. If someone may be recorded, follow the consent and notice laws that apply where the recording occurs.
        </SupportCard>
      </div>
    </main>
  );
}
