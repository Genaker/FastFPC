<?php
/**
 * Copyright ©  All rights reserved.
 * See COPYING.txt for license details.
 */
declare(strict_types=1);

namespace Mage\FPC\Console;

use Symfony\Component\Console\Command\Command;
use Symfony\Component\Console\Input\InputInterface;
use Symfony\Component\Console\Output\OutputInterface;

class Deploy extends Command
{

    /**
     * {@inheritdoc}
     */
    protected function execute(
        InputInterface $input,
        OutputInterface $output
    ): int {
        $index = BP . '/pub/index.php';
        $text = (string) file_get_contents($index);
        if (str_contains($text, 'FPC.php')) {
            $output->writeln('FPC.php was already deployed to pub/index.php');
            return Command::SUCCESS;
        }
        $file = var_export(dirname(__DIR__) . '/FPC.php', true);
        $new = preg_replace('/^<\?php\b[^\n]*\n/', "$0include {$file};\n", $text, 1, $count);
        if (!$count || file_put_contents($index, $new) === false) {
            $output->writeln("<error>Cannot change {$index}. Write this as its first line: include {$file};</error>");
            return Command::FAILURE;
        }
        $output->writeln('FPC.php deployed to pub/index.php');
        return Command::SUCCESS;
    }

    /**
     * {@inheritdoc}
     */
    protected function configure()
    {
        $this->setName("fpc:deploy");
        $this->setDescription("Deploy FPC to pub/index.php");
        parent::configure();
    }
}
