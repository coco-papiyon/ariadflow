param(
    [Parameter(Mandatory)][string]$AriadflowExe,
    [Parameter(Mandatory)][ValidatePattern('^[a-zA-Z0-9][a-zA-Z0-9-]*$')][string]$Owner,
    [Parameter(Mandatory)][ValidateRange(1,2147483647)][int]$Project
)
$ErrorActionPreference = 'Stop'
[Console]::OutputEncoding = [Text.UTF8Encoding]::new($false)
$OutputEncoding = [Console]::OutputEncoding
$exe = (Resolve-Path -LiteralPath $AriadflowExe).Path
$standard = (Resolve-Path -LiteralPath (Join-Path $PSScriptRoot '../../examples/standard/.conductor')).Path
$tag = [Guid]::NewGuid().ToString('N').Substring(0,8)
$root = Join-Path ([IO.Path]::GetTempPath()) "ariadflow-acceptance-$tag"
[void](New-Item -ItemType Directory -Path $root)
$configPath = Join-Path $root 'poller.yaml'
$branch = "trial-$tag"
$process = $null
$passed = [Collections.Generic.List[string]]::new()

function Invoke-Checked {
    param([string]$Program,[string[]]$Arguments)
    $lines = & $Program @Arguments
    if ($LASTEXITCODE -ne 0) { throw "$Program $($Arguments[0]) failed with exit code $LASTEXITCODE" }
    return ($lines -join "`n")
}
function Read-Json {
    param([string]$Program,[string[]]$Arguments)
    ConvertFrom-Json -InputObject (Invoke-Checked $Program $Arguments) -AsHashtable
}
function Use-Git {
    param([string]$Directory,[string[]]$Arguments)
    Invoke-Checked git (@('-c','core.hooksPath=NUL','-c','credential.helper=','-c','credential.helper=!gh auth git-credential','-C',$Directory)+$Arguments)
}
function Pass {
    param([string]$Message)
    $passed.Add($Message)
    [IO.File]::AppendAllText((Join-Path $root 'checks.txt'),"PASS $Message`n")
    Write-Host "PASS $Message"
}
function Wait-For {
    param([string]$Name,[scriptblock]$Condition,[int]$Seconds=100)
    $deadline = [DateTime]::UtcNow.AddSeconds($Seconds)
    do {
        if ($script:process -and $script:process.HasExited) { throw "Poller exited before $Name" }
        $value = & $Condition
        if ($value) { return $value }
        Start-Sleep -Seconds 2
    } while ([DateTime]::UtcNow -lt $deadline)
    throw "Timed out waiting for $Name"
}
function Write-Config {
    $pending = $configPath + '.new'
    # The YAML configuration models pull_request_issues as an integer-keyed map.
    $yaml = ($settings | ConvertTo-Json -Depth 25) -replace '(?m)^(\s*)"([0-9]+)"(?=\s*:)','$1$2'
    [IO.File]::WriteAllText($pending,$yaml)
    [IO.File]::Move($pending,$configPath,$true)
}
function Start-Poller {
    $script:process = Start-Process -FilePath $exe -ArgumentList ('run -config "'+$configPath+'"') -WindowStyle Hidden -PassThru `
        -RedirectStandardOutput (Join-Path $root "poller-$([Guid]::NewGuid().ToString('N').Substring(0,8)).out") `
        -RedirectStandardError (Join-Path $root "poller-$([Guid]::NewGuid().ToString('N').Substring(0,8)).err")
}
function Stop-Poller {
    if ($script:process -and !$script:process.HasExited) {
        Stop-Process -Id $script:process.Id
        $script:process.WaitForExit()
    }
    $script:process = $null
}
function Control {
    param([string]$Command,[string[]]$Arguments)
    Invoke-Checked $exe (@($Command,'-config',$configPath)+$Arguments)
}
function Queue {
    param([string]$ID)
    $arguments = @('queue','-config',$configPath)
    if ($ID) { $arguments += @('-id',$ID) }
    Read-Json $exe $arguments
}
function Result-For {
    param([string]$ID)
    $record = @(Queue $ID)[0]
    if ($record.RunState -eq 'finished' -and $record.Result) { return $record }
}
function Repo-Runs {
    param([string]$Repository,[int]$Number,[string]$Workflow,[string]$Trigger)
    @(Queue) | Where-Object { $_.Repository -ceq $Repository -and $_.TargetNumber -eq $Number -and
        $_.Workflow -ceq $Workflow -and $_.Trigger -ceq $Trigger }
}
function GitHub-Labels {
    param([string]$Repo,[int]$Number)
    $issue = Read-Json gh @('issue','view',"$Number",'--repo',$Repo,'--json','labels')
    @($issue.labels).name
}
function New-Issue {
    param([string]$Repo,[string]$Kind)
    $url = Invoke-Checked gh @('issue','create','--repo',$Repo,'--title',"Ariadflow trial $tag $Kind",'--body','Isolated acceptance test fixture.')
    if ($url -notmatch '/issues/([0-9]+)$') { throw 'Unexpected Issue URL' }
    return @{URL=$url; Number=[int]$Matches[1]}
}
function Invoke-ProjectWrite {
    param([string[]]$Arguments)
    for ($attempt=1;$attempt -le 5;$attempt++) {
        $data = (& gh project @Arguments 2>&1 | Out-String).Trim()
        if ($LASTEXITCODE -eq 0) { return $data }
        if ($attempt -eq 5 -or $data -notmatch 'temporary conflict') { throw "Project write failed: $data" }
        Start-Sleep -Seconds (2*$attempt)
    }
}
function Attach-Item {
    param([string]$URL)
    $item = Invoke-ProjectWrite @('item-add',"$Project",'--owner',$Owner,'--url',$URL,'--format','json') | ConvertFrom-Json -AsHashtable
    if (!$item.id) { throw 'Missing Project item ID' }
    return $item.id
}
function Set-ItemStatus {
    param([string]$Item,[string]$Name)
    $option = @($statusField.options | Where-Object name -CEQ $Name)
    if ($option.Count -ne 1) { throw "Missing Status option $Name" }
    [void](Invoke-ProjectWrite @('item-edit','--id',$Item,'--project-id',$projectInfo.id,'--field-id',$statusField.id,
        '--single-select-option-id',$option[0].id))
}
function Get-ItemStatus {
    param([string]$Item)
    $query='query($id:ID!){node(id:$id){... on ProjectV2Item{fieldValueByName(name:"Status"){... on ProjectV2ItemFieldSingleSelectValue{name}}}}}'
    $data = Read-Json gh @('api','graphql','-f',"query=$query",'-f',"id=$Item")
    return $data.data.node.fieldValueByName.name
}
function Wait-Config {
    $revision = (Get-FileHash -LiteralPath $configPath -Algorithm SHA256).Hash.Substring(0,12).ToLowerInvariant()
    [void](Wait-For 'active configuration revision' {
        (Invoke-WebRequest -Uri "http://$address/" -TimeoutSec 5).Content.Contains($revision)
    })
}
function Wait-NonmatchBaseline {
    param([string]$Repo,[string]$GitHub,[int]$Number,[string]$Rule)
    $issue = Read-Json gh @('issue','view',"$Number",'--repo',$GitHub,'--json','id')
    $match = '<tr><td><code>'+[regex]::Escape($Rule)+'</code></td><td><code>[^<]+</code></td><td>不一致</td>'
    [void](Wait-For "nonmatch baseline for $Rule on Issue #$Number" {
        (Invoke-WebRequest -Uri "http://$address/targets/$Repo/$($issue.id)" -TimeoutSec 5 -SkipHttpErrorCheck).Content -match $match
    })
}
function Wait-ProjectObservation {
    param([string]$Repo,[string]$GitHub,[int]$Number,[string]$Status)
    $issue = Read-Json gh @('issue','view',"$Number",'--repo',$GitHub,'--json','id')
    $tagHTML='<span class="tag">'+[Net.WebUtility]::HtmlEncode($Status)+'</span>'
    [void](Wait-For "Project snapshot $Status for Issue #$Number" {
        $html=(Invoke-WebRequest -Uri "http://$address/targets/$Repo/$($issue.id)" -TimeoutSec 5 -SkipHttpErrorCheck).Content
        $project=[regex]::Match($html,'<dt>Project Status</dt><dd>(.*?)</dd>',[Text.RegularExpressions.RegexOptions]::Singleline)
        $project.Success -and $project.Groups[1].Value.Contains($tagHTML)
    })
}
function Approve-FromDashboard {
    param([string]$Repository,[string]$GitHub,[int]$Number,[string]$Request)
    $issue = Read-Json gh @('issue','view',"$Number",'--repo',$GitHub,'--json','id')
    $uri = "http://$address/targets/$Repository/$($issue.id)"
    $page = (Invoke-WebRequest -Uri $uri -SessionVariable browser -TimeoutSec 10).Content
    $params = @{action='approve';repo=$Repository;node=$issue.id;request=$Request}
    foreach ($key in @('csrf','revision')) {
        $val = [regex]::Match($page,('name="'+$key+'" value="([A-Za-z0-9]+)"'))
        if (!$val.Success) { throw "Dashboard form field missing: $key" }
        $params[$key]=$val.Groups[1].Value
    }
    $arguments = @{Uri="http://$address/actions";Method='Post';Body=$params;WebSession=$browser;
        Headers=@{Origin="http://$address"};TimeoutSec=30}
    $reply = Invoke-WebRequest @arguments
    if (!$reply.Content.Contains('設計承認の更新を登録しました')) { throw 'Dashboard approval was not confirmed' }
}
function Write-Fixture {
    param([string]$Directory)
    $dest = Join-Path $Directory '.conductor'
    Copy-Item -LiteralPath $standard -Destination $dest -Recurse
    $script = @'
param([string]$Mode,[string]$ContextPath)
$ErrorActionPreference = 'Stop'
if ($Mode -eq 'hold') {
    [IO.File]::WriteAllText((Join-Path (Split-Path -Parent $ContextPath) 'started'),'running')
    Start-Sleep -Seconds 180
}
@{version=1;outcome='completed';code='fixture_complete';message="Windows trial: $Mode";issue_node_ids=@()} |
    ConvertTo-Json -Compress
'@
    [IO.File]::WriteAllText((Join-Path $dest 'scripts/acceptance.ps1'),$script)
    $flow = @'
workflow:
  name: acceptance-MODE
  entry_point: run
  limits:
    timeout_seconds: 200
  input:
    context_path:
      type: string
      required: true
  mcp:
    expose: false
agents:
  - name: run
    type: script
    command: pwsh.exe
    timeout: 200
    args: ['-NoLogo','-NoProfile','-NonInteractive','-File','./.conductor/scripts/acceptance.ps1','MODE','{{ workflow.input.context_path }}']
    routes:
      - to: $end
output:
  version: '{{ run.output.version }}'
  outcome: '{{ run.output.outcome }}'
  code: '{{ run.output.code }}'
  message: '{{ run.output.message }}'
'@
    foreach ($mode in @('probe','hold','develop','review','conflict')) {
        [IO.File]::WriteAllText((Join-Path $dest "workflows/acceptance-$mode.yaml"),$flow.Replace('MODE',$mode))
    }
    $file = Join-Path $dest 'standard.json'
    $s = Get-Content -LiteralPath $file -Raw | ConvertFrom-Json -AsHashtable
    $s.project = @{owner=$Owner;number=$Project;field='Status';done='Done';waiting='Todo'}
    [IO.File]::WriteAllText($file,($s | ConvertTo-Json -Depth 8))
}

try {
    Write-Host "Trial data $root"
    $login = Invoke-Checked gh @('api','user','--jq','.login')
    if ($login -cne $Owner) { throw 'Use the owner profile for the isolated test' }
    $projectInfo = Read-Json gh @('project','view',"$Project",'--owner',$Owner,'--format','json')
    if ($projectInfo.public -ne $false -or $projectInfo.title -cne 'Ariadflow Windows trial') { throw 'Use the dedicated private Project' }
    $fields = Read-Json gh @('project','field-list',"$Project",'--owner',$Owner,'--format','json')
    $statusField = @($fields.fields | Where-Object name -CEQ 'Status')[0]
    if (!$statusField.id) { throw 'Project Status field missing' }

    $listener = [Net.Sockets.TcpListener]::new([Net.IPAddress]::Loopback,0)
    $listener.Start()
    $address = "127.0.0.1:$($listener.LocalEndpoint.Port)"
    $listener.Stop()
    $settings = @{version=1;poll_interval='7s';run_timeout='95s';parallel_runs=2;dashboard_addr=$address;repositories=@()}
    $repos = @{}
    foreach ($id in @('a','b')) {
        $name = "$Owner/ariadflow-trial-$id"
        $info = Read-Json gh @('repo','view',$name,'--json','description,isPrivate,nameWithOwner')
        if (!$info.isPrivate -or $info.nameWithOwner -cne $name -or $info.description -cne 'Isolated Ariadflow Windows acceptance test fixtures') {
            throw "Unexpected repository scope: $name"
        }
        $checkout = Join-Path $root $id
        [void](New-Item -ItemType Directory -Path $checkout)
        [void](Use-Git $checkout @('init','--quiet',"--initial-branch=$branch"))
        [void](Use-Git $checkout @('remote','add','origin',"https://github.com/$name.git"))
        [void](Use-Git $checkout @('config','user.name','Ariadflow trial'))
        [void](Use-Git $checkout @('config','user.email','ariadflow-trial@example.invalid'))
        [void](Use-Git $checkout @('config','--local','--add','credential.helper',''))
        [void](Use-Git $checkout @('config','--local','--add','credential.helper','!gh auth git-credential'))
        Write-Fixture $checkout
        [IO.File]::WriteAllText((Join-Path $checkout 'conflict.txt'),"base$([Environment]::NewLine)")
        [void](Use-Git $checkout @('add','--','.'))
        [void](Use-Git $checkout @('commit','--quiet','-m','Add isolated Windows trial workflows'))
        [void](Use-Git $checkout @('push','--quiet','origin',"HEAD:refs/heads/$branch"))
        foreach ($label in @('trial-gate','trial-approved','trial-reflected')) {
            [void](Invoke-Checked gh @('label','create',$label,'--repo',$name,'--color','176447','--force'))
        }
        $record = @{id=$id;github=$name;auth_profile='default';checkout=$checkout;enabled=$false;trusted_ref="refs/heads/$branch";
            pull_request_issues=@{};workflows=@{};rules=@()}
        foreach ($mode in @('probe','hold','develop','review','conflict')) {
            $record.workflows[$mode]=@{path=".conductor/workflows/acceptance-$mode.yaml"}
        }
        $record.workflows.probe.on_result=@(@{outcome='completed';code='fixture_complete';add_labels=@('trial-reflected')})
        $repos[$id] = $record
        $settings.repositories += $record
    }
    $a=$repos.a.github
    $b=$repos.b.github
    $issueA=New-Issue $a 'manual and label'
    $issueB=New-Issue $b 'manual and Status'
    $approvalA=New-Issue $a 'label-only approval'
    $approvalB=New-Issue $b 'Status-only approval'
    $combined=New-Issue $a 'combined approval and retry'
    $bItem=Attach-Item $approvalB.URL
    Set-ItemStatus $bItem 'Todo'

    Write-Config
    [void](Invoke-Checked $exe @('run','-config',$configPath,'-once'))
    foreach ($id in @('a','b')) {
        $item=if ($id -eq 'a') {$issueA} else {$issueB}
        $request="$tag-manual-$id"
        $args=@('-repo',$id,'-workflow','probe','-number',"$($item.Number)",'-request-id',$request)
        if ((Control enqueue $args) -cne $request -or (Control enqueue $args) -cne $request) { throw 'Request replay changed the ID' }
    }

    Start-Poller
    foreach ($id in @('a','b')) { [void](Wait-For "manual $id" { Result-For "$tag-manual-$id" }) }
    [void](Wait-For 'result labels on both repositories' {
        (GitHub-Labels $a $issueA.Number) -ccontains 'trial-reflected' -and (GitHub-Labels $b $issueB.Number) -ccontains 'trial-reflected'
    })
    Pass 'manual dispatch and result effects on two private repositories, idempotent request replay'

    $repos.a.design_approval=@{add_labels=@('trial-approved')}
    $repos.b.design_approval=@{project_status=@{owner=$Owner;number=$Project;field='Status';expected_value='Todo';value='In Progress'}}
    $repos.a.rules=@(
        @{id='gate';enabled=$true;target='issue';trigger='on_match';workflow='probe';when=@{label='trial-gate'}},
        @{id='develop';enabled=$true;target='issue';trigger='on_match';workflow='develop';when=@{label='trial-approved'}}
    )
    $repos.b.rules=@(
        @{id='gate';enabled=$true;target='issue';trigger='on_match';workflow='probe';when=@{label='trial-gate'}},
        @{id='develop';enabled=$true;target='issue';trigger='on_match';workflow='develop';
           when=@{project_status=@{owner=$Owner;number=$Project;field='Status';value='In Progress'}}}
    )
    $repos.a.enabled=$true
    $repos.b.enabled=$true
    Write-Config
    [void](Wait-For 'first observations from both repositories' {
        $page=(Invoke-WebRequest -Uri "http://$address/targets" -TimeoutSec 5).Content
        $page.Contains("Ariadflow trial $tag label-only approval") -and $page.Contains("Ariadflow trial $tag Status-only approval")
    })

    Approve-FromDashboard 'a' $a $approvalA.Number "$tag-label"
    Wait-ProjectObservation 'b' $b $approvalB.Number 'Todo'
    [void](Control approve @('-repo','b','-number',"$($approvalB.Number)",'-request-id',"$tag-status"))
    [void](Wait-For 'two approval-triggered workflows' {
        @(Repo-Runs 'a' $approvalA.Number 'develop' 'on_match' | Where-Object RunState -EQ 'finished').Count -eq 1 -and
        @(Repo-Runs 'b' $approvalB.Number 'develop' 'on_match' | Where-Object RunState -EQ 'finished').Count -eq 1
    })
    if ((Get-ItemStatus $bItem) -cne 'In Progress') { throw 'Project Status was not updated' }
    Pass 'label-only and Status-only approvals each triggered develop once'

    $repos.a.design_approval=@{add_labels=@('trial-approved');project_status=@{
        owner=$Owner;number=$Project;field='Status';expected_value='Todo';value='In Progress'}}
    $repos.a.rules[1].when=@{all=@(@{label='trial-approved'},@{project_status=@{
        owner=$Owner;number=$Project;field='Status';value='In Progress'}})}
    Write-Config
    $batchID="approval-$tag-combined"
    Wait-Config
    Wait-NonmatchBaseline 'a' $a $combined.Number 'develop'
    [void](Control approve @('-repo','a','-number',"$($combined.Number)",'-request-id',"$tag-combined"))
    $failed=Wait-For 'partial approval failure' {
        $batch=@((Control effects @('-id',$batchID)) | ConvertFrom-Json -AsHashtable)[0]
        if ($batch.State -eq 'failed') { return $batch }
    }
    if ($failed.Steps[0].State -cne 'done' -or $failed.Steps[1].State -cne 'failed' -or
        @(Repo-Runs 'a' $combined.Number 'develop' 'on_match').Count -ne 0) { throw 'Partial approval was not held' }
    $combinedItem=Attach-Item $combined.URL
    Set-ItemStatus $combinedItem 'Todo'
    Wait-ProjectObservation 'a' $a $combined.Number 'Todo'
    [void](Control retry-effects @('-id',$batchID))
    [void](Wait-For 'retried approval and one downstream run' {
        @(Repo-Runs 'a' $combined.Number 'develop' 'on_match' | Where-Object RunState -EQ 'finished').Count -eq 1
    })
    if ((Get-ItemStatus $combinedItem) -cne 'In Progress') { throw 'Retried Status was not applied' }
    Pass 'combined approval held downstream until the failed step was retried'

    $repos.a.auth_profile='ariadflow-trial-nonexistent'
    Write-Config
    [void](Wait-For 'isolated authentication failure' {
        (Invoke-WebRequest -Uri "http://$address/" -TimeoutSec 5).Content.Contains('ariadflow-trial-nonexistent')
    })
    [void](Invoke-Checked gh @('issue','edit',"$($issueB.Number)",'--repo',$b,'--add-label','trial-gate'))
    [void](Wait-For 'healthy repository continues' {
        @(Repo-Runs 'b' $issueB.Number 'probe' 'on_match' | Where-Object RunState -EQ 'finished').Count -eq 1
    })
    $repos.a.auth_profile='default'
    Write-Config
    Wait-Config
    Pass 'failed GitHub profile did not stop the other repository'

    $repos.a.rules += @{
        id='pr-created';enabled=$true;target='pull_request';trigger='on_create';workflow='review';when=@{state='open'}
    },@{
        id='pr-conflict';enabled=$true;target='pull_request';trigger='on_match';workflow='conflict';when=@{all=@(@{state='open'},@{has_conflicts=$true})}
    }
    Write-Config
    Wait-Config
    Start-Sleep -Seconds 2
    $head="$branch-head"
    $repoDir=$repos.a.checkout
    $conflictFile=Join-Path $repoDir 'conflict.txt'
    [void](Use-Git $repoDir @('switch','-c',$head))
    [IO.File]::WriteAllText($conflictFile,"incoming`n")
    [void](Use-Git $repoDir @('commit','-am','Trial PR change'))
    [void](Use-Git $repoDir @('push','--quiet','origin',"HEAD:refs/heads/$head"))
    $pr=Invoke-Checked gh @('pr','create','--repo',$a,'--base',$branch,'--head',$head,'--title',"Ariadflow trial $tag PR",'--body','Acceptance fixture for on_create and mergeability.')
    if ($pr -notmatch '/pull/([0-9]+)$') { throw 'Unexpected PR URL' }
    $prNumber=[int]$Matches[1]
    $repos.a.pull_request_issues["$prNumber"]=0
    Write-Config
    [void](Wait-For 'new PR review' {
        @(Repo-Runs 'a' $prNumber 'review' 'on_create' | Where-Object RunState -EQ 'finished').Count -eq 1
    })
    [void](Invoke-Checked gh @('pr','edit',"$prNumber",'--repo',$a,'--title',"Ariadflow trial $tag PR updated"))
    [void](Invoke-Checked gh @('pr','close',"$prNumber",'--repo',$a))
    [void](Invoke-Checked gh @('pr','reopen',"$prNumber",'--repo',$a))
    [void](Use-Git $repoDir @('switch',$branch))
    [IO.File]::WriteAllText($conflictFile,"changed base`n")
    [void](Use-Git $repoDir @('commit','-am','Introduce conflict through base update'))
    [void](Use-Git $repoDir @('push','--quiet','origin',"HEAD:refs/heads/$branch"))
    [void](Wait-For 'conflict triggered by base update' {
        @(Repo-Runs 'a' $prNumber 'conflict' 'on_match' | Where-Object RunState -EQ 'finished').Count -eq 1
    })
    Start-Sleep -Seconds 9
    if (@(Repo-Runs 'a' $prNumber 'review' 'on_create').Count -ne 1 -or
        @(Repo-Runs 'a' $prNumber 'conflict' 'on_match').Count -ne 1) { throw 'Duplicate PR request' }
    Pass 'new PR, reopen and base-only conflict changes preserved trigger deduplication'

    $parent=New-Issue $a 'closed blocker'
    $last=New-Issue $a 'last blocker'
    $dependent=New-Issue $a 'waiting dependent'
    $parentItem=Attach-Item $parent.URL
    $lastItem=Attach-Item $last.URL
    $dependentItem=Attach-Item $dependent.URL
    Set-ItemStatus $parentItem 'Done'
    Set-ItemStatus $lastItem 'In Progress'
    Set-ItemStatus $dependentItem 'Todo'
    foreach ($blocker in @($parent,$last)) {
        $databaseID=Invoke-Checked gh @('api',"repos/$a/issues/$($blocker.Number)",'--jq','.id')
        [void](Invoke-Checked gh @('api','--method','POST',"repos/$a/issues/$($dependent.Number)/dependencies/blocked_by",'-F',"issue_id=$databaseID"))
    }
    [void](Invoke-Checked gh @('issue','close',"$($parent.Number)",'--repo',$a))
    $repos.a.workflows.prerequisites=@{path='.conductor/workflows/check-prerequisites.yaml';on_result=@(
        @{outcome='completed';code='dependent_prerequisites_satisfied';target_scope='dependent_issues';project_status=@{
            owner=$Owner;number=$Project;field='Status';expected_value='Todo';value='In Progress'}})}
    $repos.a.rules+=@{id='prerequisite-done';enabled=$true;target='issue';trigger='on_match';workflow='prerequisites';
        when=@{project_status=@{owner=$Owner;number=$Project;field='Status';value='Done'}}}
    Write-Config
    Wait-Config
    Wait-NonmatchBaseline 'a' $a $last.Number 'prerequisite-done'
    $early="$tag-prerequisite-wait"
    [void](Control enqueue @('-repo','a','-workflow','prerequisites','-number',"$($dependent.Number)",'-request-id',$early))
    $waiting=Wait-For 'dependent prerequisite check' { Result-For $early }
    if (($waiting.Result | ConvertFrom-Json).code -cne 'prerequisites_pending' -or (Get-ItemStatus $dependentItem) -cne 'Todo') {
        throw 'Incomplete prerequisites were not held'
    }
    Set-ItemStatus $lastItem 'Done'
    [void](Wait-For 'dependent advanced only after the last blocker' { (Get-ItemStatus $dependentItem) -ceq 'In Progress' })
    Pass 'real dependency and Project check held and then advanced an Issue with a closed blocker'

    $holdRequest="$tag-hold"
    [void](Control enqueue @('-repo','b','-workflow','hold','-number',"$($issueB.Number)",'-request-id',$holdRequest))
    $hold=Wait-For 'running child before forced exit' {
        $q=@(Queue $holdRequest)[0]
        if ($q.RunState -eq 'running' -and (Test-Path -LiteralPath (Join-Path $root "data/runs/$($q.RunID)/started"))) { return $q }
    }
    Stop-Poller
    Start-Poller
    [void](Wait-For 'recovered interrupt' {
        $q=@(Queue $holdRequest)[0]; $q.RunState -eq 'interrupted' -and $q.NeedsConfirmation
    })
    [void](Control resolve @('-id',$hold.RunID))
    [void](Wait-For 'operator confirmation' { !( @(Queue $holdRequest)[0].NeedsConfirmation ) })
    Pass 'forced Poller restart preserved interrupted run and operator confirmation'

    $chosenRuns=@(Queue)
    $evidence=@{tag=$tag;project=$projectInfo.url;repositories=@($a,$b);branch=$branch;passed=$passed;
        issues=@($issueA.URL,$issueB.URL,$approvalA.URL,$approvalB.URL,$combined.URL,$parent.URL,$last.URL,$dependent.URL);pr=$pr;runs=$chosenRuns}
    [IO.File]::WriteAllText((Join-Path $root 'evidence.json'),($evidence | ConvertTo-Json -Depth 20))
} finally {
    Stop-Poller
    Write-Host "Trial data $root"
}
