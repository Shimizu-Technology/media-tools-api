/**
 * Privacy Policy page — required for App Store submission.
 * Accessible at /privacy (no auth required).
 */
import { Link } from 'react-router-dom';
import { PrivacySection } from '../components/legal/PrivacySection';

/** Explains Media Tools data collection, processing, retention, and user controls. */
export function PrivacyPage() {
  return (
    <div className="mx-auto max-w-[60ch] px-4 py-10 sm:px-6 sm:py-16">
      <h1 className="text-large-title">
        Privacy Policy
      </h1>
      <p className="mb-10 mt-2 text-callout text-text-secondary">
        Last updated: January 2, 2027
      </p>

      <div className="space-y-9 text-body leading-7 text-text [&_a]:text-accent-text [&_a]:underline">
        <PrivacySection title="Overview">
          <p>
            ST Media Tools ("Media Tools", "we", "our") is a media transcription
            and AI-powered analysis platform built by Shimizu Technology. This
            policy explains how we collect, use, and protect your information
            when you use our iOS app and web application.
          </p>
        </PrivacySection>

        <PrivacySection title="Information We Collect">
          <ul className="list-disc pl-5 space-y-2">
            <li>
              <strong style={{ color: 'var(--color-text)' }}>Account information</strong> —
              When you create an account or sign in, we receive your email
              address and, optionally, your name. We store a salted hash of your
              password, never the password itself.
            </li>
            <li>
              <strong style={{ color: 'var(--color-text)' }}>Media content</strong> —
              Audio recordings, video URLs, and PDF files you upload for
              transcription and analysis. Audio files are stored securely on
              Amazon S3.
            </li>
            <li>
              <strong style={{ color: 'var(--color-text)' }}>Transcriptions and summaries</strong> —
              Text generated from your media content, including AI-generated
              summaries, key points, and action items.
            </li>
            <li>
              <strong style={{ color: 'var(--color-text)' }}>Chat conversations</strong> —
              Messages you send when chatting with AI about your content.
            </li>
            <li>
              <strong style={{ color: 'var(--color-text)' }}>AI output reports</strong> —
              If you report an AI response or summary, we keep the selected output,
              report category, optional note, and review status. We do not attach a
              separate copy of the source recording, transcript, or document.
            </li>
            <li>
              <strong style={{ color: 'var(--color-text)' }}>Microphone access</strong> —
              The iOS app requests microphone permission solely for recording
              audio after you deliberately start a recording. An active recording
              can continue while the app is in the background or the screen is
              locked, and stops when you use a Media Tools stop control or iOS
              interrupts the audio session. We never start listening on our own.
            </li>
          </ul>
        </PrivacySection>

        <PrivacySection title="How We Use Your Information">
          <ul className="list-disc pl-5 space-y-2">
            <li>To transcribe your audio and video content using OpenAI’s speech-to-text service</li>
            <li>To generate AI-powered summaries and enable AI chat about your content</li>
            <li>To store and organize your media library and collections</li>
            <li>To authenticate your account and protect your data</li>
            <li>To review reported AI output and improve safety safeguards</li>
          </ul>
        </PrivacySection>

        <section id="ai-processing" className="scroll-mt-24">
          <h2 className="mb-3 text-lg font-semibold" style={{ color: 'var(--color-text)' }}>
            AI Processing and Your Permission
          </h2>
          <div className="space-y-3 leading-relaxed">
            <p>
              Media Tools asks for your explicit permission before it first sends
              your content to a third-party AI service. Declining leaves recording,
              local recovery, library browsing, playback, export, and non-AI text
              extraction available, and blocks new transcription, formatting,
              AI summary, and AI chat requests on that device. Readable paragraph
              layout itself runs deterministically on our server without sending
              text to any AI provider.
            </p>
            <ul className="list-disc space-y-2 pl-5">
              <li>
                <strong style={{ color: 'var(--color-text)' }}>OpenAI</strong> receives
                audio segments for speech-to-text transcription. If OpenRouter is
                unavailable, OpenAI may also receive transcript or document text
                and chat prompts as a fallback for summaries, titles, or answers.
              </li>
              <li>
                <strong style={{ color: 'var(--color-text)' }}>OpenRouter and the model provider it selects</strong> receive
                transcript or document text, relevant source excerpts, and your chat
                prompts to produce summaries, titles, citations, and answers.
                Media Tools requires OpenRouter to route these requests only to
                zero-data-retention endpoints and denies provider data collection.
              </li>
            </ul>
            <p>
              OpenAI states that API data is not used to train its models by default.
              Its audio-transcription endpoint has no abuse-monitoring or application-state
              retention under its published API data controls; eligible direct text requests
              may be retained for abuse monitoring for up to 30 days. OpenRouter states that
              it does not retain prompt or response content unless the account opts into
              logging; Media Tools additionally requests zero-data-retention routing.
              Providers may retain non-content request metadata such as token counts and latency.
            </p>
            <p>
              Permission is stored separately for each signed-in account on each device.
              You can revoke it in Settings at any time. Revocation blocks future AI
              requests on that device; a request already being processed may finish.
            </p>
          </div>
        </section>

        <PrivacySection title="Third-Party Services">
          <ul className="list-disc pl-5 space-y-2">
            <li>
              <strong style={{ color: 'var(--color-text)' }}>Resend</strong> —
              Sends the sign-up, verification, and password-reset emails you
              request, so it receives your email address and the message.{' '}
              <a href="https://resend.com/legal/privacy-policy" className="underline" style={{ color: 'var(--color-accent-text)' }}>
                Privacy policy
              </a>
            </li>
            <li>
              <strong style={{ color: 'var(--color-text)' }}>Clerk</strong> —
              The previous sign-in provider, still used by older versions of
              the iOS app while they update.{' '}
              <a href="https://clerk.com/privacy" className="underline" style={{ color: 'var(--color-accent-text)' }}>
                Privacy policy
              </a>
            </li>
            <li>
              <strong style={{ color: 'var(--color-text)' }}>OpenAI (speech-to-text)</strong> —
              Audio transcription and fallback text processing.{' '}
              <a href="https://openai.com/enterprise-privacy/" className="underline" style={{ color: 'var(--color-accent-text)' }}>
                API privacy details
              </a>
            </li>
            <li>
              <strong style={{ color: 'var(--color-text)' }}>OpenRouter</strong> —
              Zero-data-retention routing for AI chat, summaries, and titles.{' '}
              <a href="https://openrouter.ai/privacy" className="underline" style={{ color: 'var(--color-accent-text)' }}>
                Privacy policy
              </a>
            </li>
            <li>
              <strong style={{ color: 'var(--color-text)' }}>Amazon S3</strong> —
              Secure file storage for uploaded audio.
            </li>
          </ul>
        </PrivacySection>

        <PrivacySection title="Data Retention">
          <p>
            Your content is stored as long as your account is active. You can
            delete individual items (transcriptions, audio recordings, PDFs) at
            any time from your library. Complete account deletion immediately
            purges account-owned application data and durably removes raw media
            and the sign-in identity, including retries if a provider is temporarily unavailable.
          </p>
        </PrivacySection>

        <PrivacySection title="Data Security">
          <p>
            All data is transmitted over HTTPS. Audio files are stored in
            encrypted Amazon S3 buckets. Passwords are stored as salted
            hashes, and browser sessions use secure, HttpOnly cookies that
            scripts on the page cannot read.
          </p>
        </PrivacySection>

        <PrivacySection title="Your Rights">
          <p>
            You can access, export, or delete your data at any time through the
            app. Complete account deletion is available in Settings on iPhone
            and web. See the{' '}
            <Link to="/delete-account" className="underline" style={{ color: 'var(--color-accent-text)' }}>
              account deletion instructions
            </Link>{' '}
            without needing to contact support.
          </p>
        </PrivacySection>

        <PrivacySection title="Contact">
          <p>
            If you have questions about this privacy policy, need help, or want
            to report a safety concern, visit our{' '}
            <Link to="/support" className="underline" style={{ color: 'var(--color-accent-text)' }}>
              support page
            </Link>{' '}
            or contact us at:{' '}
            <a
              href="mailto:support@shimizu-technology.com"
              className="underline"
              style={{ color: 'var(--color-accent-text)' }}
            >
              support@shimizu-technology.com
            </a>
          </p>
        </PrivacySection>
      </div>
    </div>
  );
}
