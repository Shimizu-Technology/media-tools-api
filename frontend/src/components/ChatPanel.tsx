import { useEffect, useLayoutEffect, useMemo, useRef, useState, useSyncExternalStore, type FormEvent } from 'react';
import { ArrowUp, Loader2 } from 'lucide-react';
import ReactMarkdown from 'react-markdown';
import remarkGfm from 'remark-gfm';
import rehypeSanitize from 'rehype-sanitize';
import { useNavigate } from 'react-router-dom';
import { CitationRow } from './CitationChip';
import { getChat, getErrorMessage, sendChatMessage, type ChatItemType, type ChatMessage, type Citation } from '../lib/api';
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
};

export function ChatPanel(props: ChatPanelProps) {
  const { user } = useAuthContext();
  // Late loads and sends belong to their original conversation, even if the
  // next collection uses the same panel. Drafts persist separately per user.
  return <Conversation key={JSON.stringify([user?.id, props.itemType, props.itemId])} {...props} />;
}

function Conversation({ itemId, itemType, placeholder, onCitationClick, autoFocus = false, fill = false, readOnly = false }: ChatPanelProps) {
  const { requestConsent } = useAIProcessingConsent();
  const [messages, setMessages] = useState<ChatMessage[]>([]);
  const { user } = useAuthContext();
  const draft = useMemo(() => chatDraft(user?.id, itemType, itemId), [user?.id, itemType, itemId]);
  const input = useSyncExternalStore(draft.subscribe, draft.read);
  const [isLoading, setIsLoading] = useState(true);
  const [loadError, setLoadError] = useState('');
  const [isSending, setIsSending] = useState(false);
  const [error, setError] = useState('');
  const scrollRef = useRef<HTMLDivElement>(null);
  const loadedRef = useRef(false);
  const navigate = useNavigate();

  const [attempt, setAttempt] = useState(0);
  useEffect(() => {
    let current = true;
    loadedRef.current = false;
    getChat(itemType, itemId)
      .then((response) => { if (current) setMessages(response.messages || []); })
      .catch((err: unknown) => { if (current) setLoadError(getErrorMessage(err)); })
      .finally(() => { if (current) setIsLoading(false); });
    return () => { current = false; };
  }, [itemId, itemType, attempt]);

  const retryLoad = () => {
    setLoadError('');
    setIsLoading(true);
    setAttempt((n) => n + 1);
  };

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
  const canSend = !readOnly && !isLoading && !loadError && !isSending && Boolean(input.trim());
  const send = async (event?: FormEvent) => {
    event?.preventDefault();
    const text = input.trim();
    if (!canSend) return;
    if (!(await requestConsent())) return;
    setIsSending(true);
    setError('');
    try {
      const response = await draft.send(input, () => sendChatMessage(itemType, itemId, text));
      setMessages((previous) => [...previous, ...response.messages]);
    } catch (err) {
      setError(getErrorMessage(err));
    } finally {
      setIsSending(false);
    }
  };

  return (
    <div className={`flex min-h-0 flex-col ${fill ? 'h-full' : ''}`}>
      <div ref={scrollRef} className={`min-h-0 overflow-y-auto overscroll-contain ${fill ? 'flex-1' : 'max-h-[min(60dvh,520px)]'}`} aria-live="polite">
        {isLoading ? (
          <p className="flex min-h-11 items-center gap-2 text-callout text-text-secondary" role="status"><Loader2 className="h-4 w-4 animate-spin" />Loading the conversation…</p>
        ) : loadError && messages.length === 0 ? (
          <div className="py-2">
            <Notice tone="error" action={<Button variant="plain" onClick={retryLoad}>Try again</Button>}>
              {loadError}
            </Notice>
          </div>
        ) : messages.length === 0 ? (
          <p className="py-2 text-callout text-text-secondary">{readOnly ? 'No previous questions.' : 'Ask anything about this. Answers cite where they came from.'}</p>
        ) : (
          <ol className="space-y-5 pb-2">
            {messages.map((message) => message.role === 'user' ? (
              <li key={message.id} className="flex justify-end">
                <p className="max-w-[85%] whitespace-pre-wrap rounded-lg bg-fill px-3.5 py-2.5 text-callout">{message.content}</p>
              </li>
            ) : (
              <li key={message.id}>
                <div className="text-[1.0625rem] leading-7 [&_a]:text-accent-text [&_a]:underline [&_code]:rounded-sm [&_code]:bg-fill [&_code]:px-1 [&_code]:font-mono [&_code]:text-[0.875em] [&_li]:mt-1 [&_ol]:list-decimal [&_ol]:pl-5 [&_p+p]:mt-3 [&_pre]:overflow-x-auto [&_pre]:rounded-md [&_pre]:bg-fill [&_pre]:p-3 [&_ul]:list-disc [&_ul]:pl-5 [&_strong]:font-semibold">
                  <ReactMarkdown remarkPlugins={[remarkGfm]} rehypePlugins={[rehypeSanitize]} components={{ a: ({ children, href }) => <a href={href} target="_blank" rel="noreferrer">{children}</a> }}>{message.content}</ReactMarkdown>
                </div>
                <CitationRow citations={message.citations} onClick={openCitation} />
                <AIContentReportButton targetType="chat_message" targetId={message.id} label="Report answer" />
              </li>
            ))}
            {isSending && <li className="flex items-center gap-2 text-callout text-text-secondary" role="status"><Loader2 className="h-4 w-4 animate-spin" />Thinking…</li>}
          </ol>
        )}
      </div>
      {error && <div className="mt-3"><Notice tone="error">{error}</Notice></div>}
      {readOnly ? (
        <p className="mt-3 text-callout text-text-secondary" role="status">You can ask new questions once processing finishes successfully.</p>
      ) : (
        <form onSubmit={(event) => void send(event)} className="mt-3 flex items-end gap-2 rounded-[24px] bg-surface-2 py-0.5 pl-4 pr-0.5">
          <label className="sr-only" htmlFor={`ask-${itemType}-${itemId}`}>{placeholder}</label>
          <textarea
            id={`ask-${itemType}-${itemId}`}
            value={input}
            onChange={(event) => draft.write(event.target.value)}
            onKeyDown={(event) => {
              if (event.key === 'Enter' && !event.shiftKey && !event.nativeEvent.isComposing) {
                event.preventDefault();
                void send();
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
