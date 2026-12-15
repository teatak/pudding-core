$ErrorActionPreference = 'Stop'
[Console]::InputEncoding = [Console]::OutputEncoding = [System.Text.UTF8Encoding]::new($false)

# Return only complete, literal invocations. Never evaluate an expression to
# discover a value. Go checks the exact spellings, switches and file targets.
function Get-LiteralCommand {
    if ($ast.EndBlock.Statements.Count -ne 1 -or $source -match '[`\r\n]') { return }
    $pipeline = $ast.EndBlock.Statements[0]
    if ($pipeline -isnot [System.Management.Automation.Language.PipelineAst] -or
        $pipeline.Background -or $pipeline.PipelineElements.Count -ne 1) { return }
    $cmd = $pipeline.PipelineElements[0]
    if ($cmd -isnot [System.Management.Automation.Language.CommandAst] -or
        $cmd.InvocationOperator -ne 'Unknown' -or $cmd.Redirections.Count -ne 0 -or
        -not $cmd.Extent.Text.Equals($source.Trim())) { return }
    # Do not emit a partial prefix when a later element fails validation.
    $parts = [System.Collections.Generic.List[string]]::new()
    foreach ($element in $cmd.CommandElements) {
        if ($element -is [System.Management.Automation.Language.CommandParameterAst]) {
            if ($null -ne $element.Argument) { return }
        } elseif ($element -isnot [System.Management.Automation.Language.StringConstantExpressionAst] -and
                  $element -isnot [System.Management.Automation.Language.ConstantExpressionAst]) {
            return
        }
        $parts.Add($element.Extent.Text)
    }
    # Reject comments, stop-parsing markers and any other unconsumed text.
    if (($parts -join ' ').Equals(($cmd.Extent.Text -replace '[ \t]+', ' '))) { return $parts }
}

function Get-PuddingPreflight([string]$source) {
    $tokens = $null
    $parseErrors = $null
    $ast = [System.Management.Automation.Language.Parser]::ParseInput($source, [ref]$tokens, [ref]$parseErrors)
    $background = $ast.Find({ param($node)
        ($node -is [System.Management.Automation.Language.PipelineAst] -or
         $node -is [System.Management.Automation.Language.PipelineChainAst]) -and $node.Background
    }, $true)

    [ordered]@{
        major = $PSVersionTable.PSVersion.Major
        edition = $PSVersionTable.PSEdition
        arch = [System.Runtime.InteropServices.RuntimeInformation]::ProcessArchitecture.ToString()
        errors = @($parseErrors | ForEach-Object { $_.Message })
        background = $null -ne $background
        words = @(Get-LiteralCommand)
    } | ConvertTo-Json -Compress
}

# A single base64 line carries a UTF-8 command, including embedded newlines.
# Only parse the decoded text. Keep ASTs and results local to this request.
while ($null -ne ($request = [Console]::In.ReadLine())) {
    $result = Get-PuddingPreflight ([Text.Encoding]::UTF8.GetString([Convert]::FromBase64String($request)))
    [Console]::Out.WriteLine($result)
    $request = $result = $null
}
