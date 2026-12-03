import * as vscode from 'vscode';
import { MailReservation, NtmClient } from './ntmClient';

/**
 * Normalize a workspace URI's relative path to POSIX `/` separators.
 */
export function normalizeWorkspaceRelativePath(uri: vscode.Uri): string {
    return vscode.workspace.asRelativePath(uri, false)
        .replace(/\\/g, '/')
        .replace(/^\.\//, '');
}

/**
 * Match a workspace-relative path against an Agent Mail glob reservation pattern.
 * Normalizes both path and pattern to POSIX `/` separators and supports `*`, `**`, and `?`.
 */
export function matchesReservationPattern(rawPath: string, rawPattern: string): boolean {
    const normPath = rawPath.replace(/\\/g, '/').replace(/^\.\//, '').replace(/^\/+/, '');
    const normPattern = rawPattern.replace(/\\/g, '/').replace(/^\.\//, '').replace(/^\/+/, '');

    if (!normPath || !normPattern) {
        return false;
    }

    let regexPattern = normPattern
        .replace(/[.+^${}()|[\]\\]/g, '\\$&')
        .replace(/\/\*\*\//g, '<<<GLOBSTAR_MID>>>')
        .replace(/^\*\*\//, '<<<GLOBSTAR_START>>>')
        .replace(/\/\*\*$/, '<<<GLOBSTAR_END>>>')
        .replace(/\*\*/g, '<<<GLOBSTAR_ANY>>>')
        .replace(/\*/g, '[^/]*')
        .replace(/\?/g, '[^/]')
        .replace(/<<<GLOBSTAR_MID>>>/g, '(?:/|/.*/)')
        .replace(/<<<GLOBSTAR_START>>>/g, '(?:.*/)?')
        .replace(/<<<GLOBSTAR_END>>>/g, '/.+')
        .replace(/<<<GLOBSTAR_ANY>>>/g, '.*');

    regexPattern = '^' + regexPattern + '$';

    try {
        const regex = new RegExp(regexPattern);
        return regex.test(normPath);
    } catch {
        return normPath === normPattern;
    }
}

/**
 * FileDecorationProvider for showing NTM file reservation status in the explorer.
 * Files with active reservations show a lock badge indicating which agent holds them.
 */
export class NtmFileDecorationProvider implements vscode.FileDecorationProvider {
    private reservations: MailReservation[] = [];
    private workspaceRoot: string | undefined;
    private disposed = false;
    private refreshInFlight = false;

    private _onDidChangeFileDecorations = new vscode.EventEmitter<vscode.Uri | vscode.Uri[] | undefined>();
    readonly onDidChangeFileDecorations = this._onDidChangeFileDecorations.event;

    constructor(private readonly client: NtmClient) {
        this.workspaceRoot = vscode.workspace.workspaceFolders?.[0]?.uri.fsPath;
    }

    /**
     * Update reservations from NTM and trigger decoration refresh.
     * Transient poll failures retain the last known reservations instead of
     * flashing all explorer lock badges off.
     */
    async refresh(): Promise<void> {
        if (this.disposed || this.refreshInFlight) {
            return;
        }
        this.refreshInFlight = true;
        try {
            const mail = await this.client.getMail();
            if (this.disposed) {
                return;
            }
            const reservationReadFailed = (mail.warnings ?? []).some(w =>
                w.startsWith('list_reservations failed')
            );
            if (mail.available === false || reservationReadFailed) {
                return;
            }
            const isInboxOnlyError =
                typeof mail.error === 'string' && mail.error.startsWith('fetch_inbox ');
            if (mail.error && !isInboxOnlyError && !Array.isArray(mail.file_reservations)) {
                return;
            }
            this.reservations = Array.isArray(mail.file_reservations) ? mail.file_reservations : [];
            this._onDidChangeFileDecorations.fire(undefined);
        } catch {
            // Preserve last known reservation decorations across transient errors.
        } finally {
            this.refreshInFlight = false;
        }
    }

    /**
     * Set reservations directly (useful for testing and immediate state sync).
     */
    public setReservations(reservations: MailReservation[]): void {
        if (this.disposed) {
            return;
        }
        this.reservations = reservations;
        this._onDidChangeFileDecorations.fire(undefined);
    }

    /**
     * Provide decoration for a URI if it matches a reservation pattern.
     */
    provideFileDecoration(uri: vscode.Uri): vscode.FileDecoration | undefined {
        const currentRoot = vscode.workspace.workspaceFolders?.[0]?.uri.fsPath ?? this.workspaceRoot;
        if (!currentRoot || this.reservations.length === 0) {
            return undefined;
        }

        const relativePath = normalizeWorkspaceRelativePath(uri);
        const normalizedFull = (uri.fsPath || '').replace(/\\/g, '/');
        const normalizedRoot = currentRoot.replace(/\\/g, '/').replace(/\/+$/, '');
        if (
            normalizedFull &&
            relativePath === normalizedFull &&
            !normalizedFull.startsWith(normalizedRoot + '/')
        ) {
            return undefined;
        }

        const matches = this.reservations.filter(res =>
            matchesReservationPattern(relativePath, res.pattern)
        );
        if (matches.length === 0) {
            return undefined;
        }

        const uniqueHolders = Array.from(
            new Set(matches.map(res => res.agent).filter(Boolean))
        ).sort((a, b) => a.localeCompare(b));
        const hasExclusive = matches.some(res => res.exclusive);
        const reasons = Array.from(
            new Set(matches.map(res => res.reason).filter((r): r is string => Boolean(r)))
        );
        const reasonSuffix = reasons.length > 0 ? ` (${reasons.join('; ')})` : '';

        if (hasExclusive && uniqueHolders.length > 1) {
            return {
                badge: '⚠',
                tooltip: `Reservation conflict (${uniqueHolders.join(', ')})${reasonSuffix}`,
                color: new vscode.ThemeColor('gitDecoration.conflictingResourceForeground'),
            };
        }

        const holderLabel = uniqueHolders.join(', ') || matches[0].agent;
        return {
            badge: hasExclusive ? '🔒' : '👁',
            tooltip: `${hasExclusive ? 'Locked' : 'Watched'} by ${holderLabel}${reasonSuffix}`,
            color: hasExclusive
                ? new vscode.ThemeColor('gitDecoration.modifiedResourceForeground')
                : new vscode.ThemeColor('gitDecoration.untrackedResourceForeground'),
        };
    }

    dispose(): void {
        this.disposed = true;
        this._onDidChangeFileDecorations.dispose();
    }
}

/**
 * Create and register the file decoration provider.
 * Returns disposable for cleanup.
 */
export function registerFileDecorations(
    context: vscode.ExtensionContext,
    client: NtmClient
): { provider: NtmFileDecorationProvider; disposable: vscode.Disposable } {
    const provider = new NtmFileDecorationProvider(client);

    const disposable = vscode.window.registerFileDecorationProvider(provider);

    let disposed = false;
    provider.refresh();

    const interval = setInterval(() => {
        if (!disposed) {
            provider.refresh();
        }
    }, 10000);
    context.subscriptions.push({
        dispose: () => {
            disposed = true;
            clearInterval(interval);
            provider.dispose();
        },
    });

    return { provider, disposable };
}
