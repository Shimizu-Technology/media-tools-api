import { useEffect, useLayoutEffect, useMemo, useRef, useState, useSyncExternalStore, type FormEvent } from 'react';
import { ArrowUp, Loader2, RotateCcw } from 'lucide-react';
import ReactMarkdown from 'react-markdown';
import remarkGfm from 'remark-gfm';
import rehypeSanitize from 'rehype-sanitize';
import { useNavigate } from 'react-router-dom';
import { CitationRow } from './CitationChip';
import { getChat, getErrorMessage, sendChatMessage, type ChatItemType, type ChatMessage, type Citation } from '../lib/api';
import { conversationMessages, isSourceChanged, questionFor, supersededNote, type ConversationMessage } from '../lib/chatConversation';
import { chatDraft } from '../lib/chatDraft';
import { itemDetailPath } from '../lib/library';
import { useAuthContext } from '../contexts/useAuthContext';
import { useAIProcessingConsent } from '../contexts/useAIProcessingConsent';
import { AIContentReportButton } from './AIContentReportButton';
import { Button } from './ui/Button';
import { Notice } from './ui/Field';

/**
 * Questions and answers about one item or collection. The conversation
 * scrolls inside its own box, and only when a new message arrives: opening an
 * item never moves the page.
 */
type ChatPanelProps = {
  itemId: string;
  itemType: ChatItemType;
  placeholder: string;
  onCitationClick?: (citation: Citation) => void;
  autoFocus?: boolean;
  /** Grow to the container's height (sheet, side panel) instead of a fixed box. */
  fill?: boolean;
  readOnly?: boolean;
  /** Changes when the item's published source does; the saved conversation is then read again. */
  sourceVersion?: string;
  /** The server reported a newer source than this page is showing. */
  onSourceChanged?: () => void;
};

type Saved = { key: string; sourceVersion: string; messages: ConversationMessage[]; error: string };
type Sent = { sourceVersion: string; messages: ChatMessage[] };
type Failure = { message: string; sourceChanged: boolean; question: string; fromDraft: boolean };

export function ChatPanel(props: ChatPanelProps) {
  const { user } = useAuthContext();
  // Late loads and sends belong to their original conversation, even if the
  // next collection uses the same panel. Drafts persist separately per user.
  return <Conversation key={JSON.stringify([user?.id, props.itemType, props.itemId])} {...props} />;
}

function Conversation({ itemId, itemType, placeholder, onCitationClick, autoFocus = false, fill = false, readOnly = false, sourceVersion = '', onSourceChanged }: ChatPanelProps) {
  const { requestConsent } = useAIProcessingConsent();
  const { user } = useAuthContext();
  const draft = useMemo(() => chatDraft(user?.id, itemType, itemId), [user?.id, itemType, itemId]);
  const input = useSyncExternalStore(draft.subscribe, draft.read);
  const [attempt, setAttempt] = useState(0);
  // Everything shown belongs to one read of the conversation. When the source
  // changes, the old read stops matching at once, so an answer from the
  // replaced transcript is never on screen without its note.
  const readKey = `${sourceVersion}:${attempt}`;
  const [saved, setSaved] = useState<Saved | null>(null);
  // A saved turn, until the conversation has been read again. Only that read
  // can tell which earlier answers the new one has overtaken.
  const [sent, setSent] = useState<Sent | null>(null);
  const isReading = saved?.key !== readKey;
  const loadError = isReading ? '' : saved.error;
  const messages = useMemo<ConversationMessage[]>(() => {
    if (saved?.key === readKey && !saved.error) return saved.messages;
    // The answer was current when it was saved. If the source has changed
    // since it was asked, wait for the read to say so.
    if (sent?.sourceVersion !== sourceVersion) return [];
    // If the read failed, the earlier answers are unchecked and stay hidden.
    const earlier = saved && saved.key !== readKey && saved.sourceVersion === sourceVersion ? saved.messages : [];
    return [...earlier, ...sent.messages.filter((message) => !earlier.some(({ id }) => id === message.id))];
  }, [readKey, saved, sent, sourceVersion]);
  const isLoading = isReading && messages.length === 0;
  const startedEmpty = saved?.messages.length === 0 && !saved.error;
  const [isSending, setIsSending] = useState(false);
  const [askingAgain, setAskingAgain] = useState('');
  const [failure, setFailure] = useState<Failure | null>(null);
  const scrollRef = useRef<HTMLDivElement>(null);
  const loadedRef = useRef(false);
  const navigate = useNavigate();

  useEffect(() => {
    let current = true;
    loadedRef.current = false;
    getChat(itemType, itemId)
      .then((response) => {
        if (!current) return;
        setSaved({ key: readKey, sourceVersion, messages: conversationMessages(response), error: '' });
        setSent(null);
      })
      .catch((err: unknown) => { if (current) setSaved({ key: readKey, sourceVersion, messages: [], error: getErrorMessage(err) }); });
    return () => { current = false; };
  }, [itemId, itemType, readKey, sourceVersion]);

  const reload = () => setAttempt((n) => n + 1);

  // Scroll the conversation box itself, never the page. The first load lands
  // on the latest message without animating.
  useLayoutEffect(() => {
    const box = scrollRef.current;
    if (!box || isLoading) return;
    box.scrollTo({ top: box.scrollHeight, behavior: loadedRef.current ? 'smooth' : 'auto' });
    loadedRef.current = true;
  }, [messages, isSending, isLoading]);

  const openCitation = (citation: Citation) => {
    if (onCitationClick) return onCitationClick(citation);
    const params = new URLSearchParams();
    if (typeof citation.start_ms === 'number') params.set('t', String(Math.floor(citation.start_ms / 1000)));
    if (typeof citation.page_number === 'number') params.set('page', String(citation.page_number));
    const search = params.toString();
    navigate(`${itemDetailPath(citation.item_type, citation.item_id)}${search ? `?${search}` : ''}`);
  };

  // A late history retry could replace or duplicate an answer. Keep the
  // draft editable until this conversation has loaded successfully.
  const canAsk = !readOnly && !isReading && !loadError && !isSending;
  const canSend = canAsk && Boolean(input.trim());
  const ask = async (question: string, fromDraft: boolean) => {
    if (!canAsk || !question) return;
    if (!(await requestConsent())) return;
    setIsSending(true);
    setAskingAgain(fromDraft ? '' : question);
    setFailure(null);
    try {
      const request = () => sendChatMessage(itemType, itemId, question);
      // Asking an earlier question again leaves the draft alone.
      const response = fromDraft ? await draft.send(input, request) : await request();
      // A recording can have been replaced since the last read, and the new
      // answer already uses it. Read again so earlier answers get their note.
      setSent({ sourceVersion, messages: response.messages });
      reload();
    } catch (err) {
      const sourceChanged = isSourceChanged(err);
      setFailure({ message: getErrorMessage(err), sourceChanged, question, fromDraft });
      if (sourceChanged) {
        // Nothing was saved. Read the conversation again so earlier answers
        // get their note, and let the page pick up the new transcript.
        reload();
        onSourceChanged?.();
      }
    } finally {
      setIsSending(false);
      setAskingAgain('');
    }
  };
  const send = (event?: FormEvent) => {
    event?.preventDefault();
    if (canSend) void ask(input.trim(), true);
  };
  const retryFailed = () => {
    if (!failure) return;
    // The question is still in the box and may have been edited since.
    void ask(failure.fromDraft ? input.trim() : failure.question, failure.fromDraft);
  };

  return (
    <div className={`flex min-h-0 flex-col ${fill ? 'h-full' : ''}`}>
      <div ref={scrollRef} className={`min-h-0 overflow-y-auto overscroll-contain ${fill ? 'flex-1' : 'max-h-[min(60dvh,520px)]'}`} aria-live="polite">
        {isLoading ? (
          <p className="flex min-h-11 items-center gap-2 text-callout text-text-secondary" role="status"><Loader2 className="h-4 w-4 animate-spin" />Loading the conversation…</p>
        ) : loadError && !sent ? (
          <div className="py-2">
            <Notice tone="error" action={<Button variant="plain" onClick={reload}>Try again</Button>}>
              {loadError}
            </Notice>
          </div>
        ) : messages.length === 0 && !askingAgain && !sent ? (
          <p className="py-2 text-callout text-text-secondary">{readOnly ? 'No previous questions.' : 'Ask anything about this. Answers cite where they came from.'}</p>
        ) : (
          <ol className="space-y-5 pb-2">
            {messages.map((message, index) => message.role === 'user' ? (
              <li key={message.id} className="flex justify-end">
                <p className="max-w-[85%] whitespace-pre-wrap rounded-lg bg-fill px-3.5 py-2.5 text-callout">{message.content}</p>
              </li>
            ) : (
              <li key={message.id}>
                <div className={`text-[1.0625rem] leading-7 ${message.superseded ? 'text-text-secondary' : ''} [&_a]:text-accent-text [&_a]:underline [&_code]:rounded-sm [&_code]:bg-fill [&_code]:px-1 [&_code]:font-mono [&_code]:text-[0.875em] [&_li]:mt-1 [&_ol]:list-decimal [&_ol]:pl-5 [&_p+p]:mt-3 [&_pre]:overflow-x-auto [&_pre]:rounded-md [&_pre]:bg-fill [&_pre]:p-3 [&_ul]:list-disc [&_ul]:pl-5 [&_strong]:font-semibold`}>
                  <ReactMarkdown remarkPlugins={[remarkGfm]} rehypePlugins={[rehypeSanitize]} components={{ a: ({ children, href }) => <a href={href} target="_blank" rel="noreferrer">{children}</a> }}>{message.content}</ReactMarkdown>
                </div>
                <CitationRow citations={message.citations} onClick={openCitation} />
                {message.superseded && (
                  <div className="mt-2" data-superseded-answer>
                    {/* The button sits under the text: beside it, the side panel leaves one word per line. */}
                    <Notice tone="warning">
                      {supersededNote(itemType, message)}
                      {!readOnly && questionFor(messages, index) && (
                        <div className="-mb-2 -ml-4"><Button variant="plain" disabled={!canAsk} icon={<RotateCcw className="h-4 w-4" aria-hidden="true" />} onClick={() => void ask(questionFor(messages, index), false)}>Ask again</Button></div>
                      )}
                    </Notice>
                  </div>
                )}
                <AIContentReportButton targetType="chat_message" targetId={message.id} label="Report answer" />
              </li>
            ))}
            {askingAgain && (
              <li className="flex justify-end">
                <p className="max-w-[85%] whitespace-pre-wrap rounded-lg bg-fill px-3.5 py-2.5 text-callout">{askingAgain}</p>
              </li>
            )}
            {isReading && !isSending && !startedEmpty && <li className="flex items-center gap-2 text-callout text-text-secondary" role="status"><Loader2 className="h-4 w-4 animate-spin" />Checking earlier answers…</li>}
            {isSending && <li className="flex items-center gap-2 text-callout text-text-secondary" role="status"><Loader2 className="h-4 w-4 animate-spin" />Thinking…</li>}
          </ol>
        )}
      </div>
      {loadError && sent && (
        <div className="mt-3" data-history-unchecked>
          <Notice tone="warning">
            Your question and its answer are saved, but the rest of the conversation could not be loaded.
            <div className="-mb-2 -ml-4"><Button variant="plain" icon={<RotateCcw className="h-4 w-4" aria-hidden="true" />} onClick={reload}>Refresh</Button></div>
          </Notice>
        </div>
      )}
      {failure && !isSending && (
        <div className="mt-3">
          <Notice tone="error">
            {failure.message}
            {!readOnly && <div className="-mb-2 -ml-4"><Button variant="plain" disabled={failure.fromDraft ? !canSend : !canAsk} onClick={retryFailed}>{failure.sourceChanged ? 'Ask again' : 'Try again'}</Button></div>}
          </Notice>
        </div>
      )}
      {readOnly ? (
        <p className="mt-3 text-callout text-text-secondary" role="status">You can ask new questions once processing finishes.</p>
      ) : (
        <form onSubmit={send} className="mt-3 flex items-end gap-2 rounded-[24px] bg-surface-2 py-0.5 pl-4 pr-0.5">
          <label className="sr-only" htmlFor={`ask-${itemType}-${itemId}`}>{placeholder}</label>
          <textarea
            id={`ask-${itemType}-${itemId}`}
            value={input}
            onChange={(event) => draft.write(event.target.value)}
            onKeyDown={(event) => {
              if (event.key === 'Enter' && !event.shiftKey && !event.nativeEvent.isComposing) {
                event.preventDefault();
                send();
              }
            }}
            placeholder={placeholder}
            rows={1}
            readOnly={isSending}
            autoFocus={autoFocus}
            data-autofocus={autoFocus || undefined}
            className="max-h-40 min-h-[42px] flex-1 resize-none bg-transparent py-2.5 leading-6 text-text outline-none placeholder:text-text-secondary [field-sizing:content]"
          />
          <button type="submit" aria-label="Send" disabled={!canSend} className="pressable flex h-11 w-11 shrink-0 items-center justify-center rounded-full bg-accent-fill text-on-accent disabled:opacity-40">
            {isSending ? <Loader2 className="h-4 w-4 animate-spin" /> : <ArrowUp className="h-[18px] w-[18px]" />}
          </button>
        </form>
      )}
    </div>
  );
}
